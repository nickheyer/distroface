package certs

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/mholt/acmez/v3"
	"github.com/mholt/acmez/v3/acme"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
)

// Longest wait on one answer from the directory
const directoryTimeout = 20 * time.Second

// Removing the probe record outlives a cancelled request
const probeCleanupTimeout = time.Minute

// Sent to the directory by verification requests
const verifyUserAgent = "distroface acme-verify"

type verifyRun struct {
	resp *v1.VerifyACMEResponse
}

func (r *verifyRun) add(kind v1.ACMECheckKind, state v1.ACMECheckState, format string, args ...any) {
	r.resp.Checks = append(r.resp.Checks, &v1.ACMECheck{Kind: kind, State: state, Detail: fmt.Sprintf(format, args...)})
}

func (r *verifyRun) pass(kind v1.ACMECheckKind, format string, args ...any) {
	r.add(kind, v1.ACMECheckState_ACME_CHECK_STATE_PASSED, format, args...)
}

func (r *verifyRun) fail(kind v1.ACMECheckKind, format string, args ...any) {
	r.add(kind, v1.ACMECheckState_ACME_CHECK_STATE_FAILED, format, args...)
}

func (r *verifyRun) skip(kind v1.ACMECheckKind, format string, args ...any) {
	r.add(kind, v1.ACMECheckState_ACME_CHECK_STATE_SKIPPED, format, args...)
}

// Dry run of everything an order would use
func (e *Engine) VerifyACME(ctx context.Context, domain string) *v1.VerifyACMEResponse {
	domain = bareHost(domain)
	run := &verifyRun{resp: &v1.VerifyACMEResponse{Hostname: domain}}
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()

	const (
		settingsKind  = v1.ACMECheckKind_ACME_CHECK_KIND_SETTINGS
		directoryKind = v1.ACMECheckKind_ACME_CHECK_KIND_DIRECTORY
		accountKind   = v1.ACMECheckKind_ACME_CHECK_KIND_ACCOUNT
		challengeKind = v1.ACMECheckKind_ACME_CHECK_KIND_CHALLENGE
	)
	m := e.verifySettings(ctx, run, domain)
	if m == nil {
		for _, kind := range []v1.ACMECheckKind{directoryKind, accountKind, challengeKind} {
			run.skip(kind, "not run, the stored settings cannot order")
		}
		return run.resp
	}
	run.resp.DirectoryUrl = m.issuer.CA

	client := &http.Client{
		Timeout: directoryTimeout,
		Transport: &http.Transport{
			Proxy:           http.ProxyFromEnvironment,
			TLSClientConfig: &tls.Config{RootCAs: m.issuer.TrustedRoots, MinVersion: tls.VersionTLS12},
		},
	}
	defer client.CloseIdleConnections()

	if dir := e.verifyDirectory(ctx, run, m, client); dir != nil {
		e.verifyAccount(ctx, run, m, client, dir)
	} else {
		run.skip(accountKind, "not run, the directory did not answer")
	}
	e.verifyChallenge(ctx, run, m, domain)

	run.resp.Ok = true
	for _, c := range run.resp.Checks {
		if c.State == v1.ACMECheckState_ACME_CHECK_STATE_FAILED {
			run.resp.Ok = false
		}
	}
	return run.resp
}

// Account an order would use, nil when unusable
func (e *Engine) verifySettings(ctx context.Context, run *verifyRun, domain string) *acmeManager {
	kind := v1.ACMECheckKind_ACME_CHECK_KIND_SETTINGS
	if !issuableHost(domain) {
		run.fail(kind, "hostname %q cannot receive a public certificate, use a dns name that is not localhost or an ip", domain)
		return nil
	}
	m := e.managerForHost(ctx, domain)
	if m == nil {
		run.fail(kind, "the acme directory url points at this instance, which cannot enroll with its own ca")
		return nil
	}
	if m.err != nil {
		run.fail(kind, "%s", m.err.Error())
		return nil
	}
	if err := e.hostPolicy(ctx, domain); err != nil {
		run.fail(kind, "%s", err.Error())
		return nil
	}
	subject := e.certSubject(ctx, m, domain)
	if strings.HasPrefix(subject, "*.") && !m.dns01() {
		run.fail(kind, "wildcard %q needs the dns-01 challenge, a ca validates wildcards no other way", subject)
		return nil
	}
	account := "a new or previously registered account"
	if m.issuer.AccountKeyPEM != "" {
		account = "the stored account key"
	} else if m.issuer.Email != "" {
		account = "the account of " + m.issuer.Email
	}
	run.pass(kind, "orders %s from %s with %s", subject, m.issuer.CA, account)
	return m
}

// Fetches the directory document the way an order would
func (e *Engine) verifyDirectory(ctx context.Context, run *verifyRun, m *acmeManager, client *http.Client) *acme.Directory {
	kind := v1.ACMECheckKind_ACME_CHECK_KIND_DIRECTORY
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.issuer.CA, nil)
	if err != nil {
		run.fail(kind, "%s is not a usable url: %v", m.issuer.CA, err)
		return nil
	}
	req.Header.Set("User-Agent", verifyUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		run.fail(kind, "the directory did not answer: %v", err)
		return nil
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		run.fail(kind, "the directory answer broke off: %v", err)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		var problem acme.Problem
		reason := ""
		if json.Unmarshal(body, &problem) == nil && problem.Detail != "" {
			reason = " (" + problem.Detail + ")"
		}
		run.fail(kind, "%s answered http %d%s, this url is not the directory document of an acme ca", m.issuer.CA, resp.StatusCode, reason)
		return nil
	}
	var dir acme.Directory
	if err := json.Unmarshal(body, &dir); err != nil || dir.NewNonce == "" || dir.NewAccount == "" || dir.NewOrder == "" {
		run.fail(kind, "%s answered, but not with the directory document of an acme ca", m.issuer.CA)
		return nil
	}
	detail := "the directory document is served"
	if dir.Meta != nil && dir.Meta.ExternalAccountRequired {
		detail += ", this ca requires external account binding"
	}
	run.pass(kind, "%s", detail)
	return &dir
}

// Looks a stored account key up without registering anything
func (e *Engine) verifyAccount(ctx context.Context, run *verifyRun, m *acmeManager, client *http.Client, dir *acme.Directory) {
	kind := v1.ACMECheckKind_ACME_CHECK_KIND_ACCOUNT
	needsBinding := dir.Meta != nil && dir.Meta.ExternalAccountRequired
	if m.issuer.AccountKeyPEM == "" {
		if needsBinding && m.issuer.ExternalAccount == nil {
			run.fail(kind, "this ca registers accounts only with external account binding, set the key id and hmac key it issued")
			return
		}
		who := "this instance"
		if m.issuer.Email != "" {
			who = m.issuer.Email
		}
		run.skip(kind, "no account key is stored, the first order registers an account for %s or reuses the one registered before, only an order confirms it", who)
		return
	}
	signer, err := certmagic.PEMDecodePrivateKey([]byte(m.issuer.AccountKeyPEM))
	if err != nil {
		run.fail(kind, "the stored account key does not parse: %v", err)
		return
	}
	lookup := &acme.Client{Directory: m.issuer.CA, HTTPClient: client, UserAgent: verifyUserAgent}
	account, err := lookup.GetAccount(ctx, acme.Account{PrivateKey: signer})
	if err != nil {
		run.fail(kind, "the directory does not know the stored account key: %v", err)
		return
	}
	if account.Status != "" && account.Status != acme.StatusValid {
		run.fail(kind, "the account %s behind the stored key is %s", account.Location, account.Status)
		return
	}
	run.pass(kind, "the directory knows the stored account key as %s", account.Location)
}

// Exercises whatever would answer the validation challenge
func (e *Engine) verifyChallenge(ctx context.Context, run *verifyRun, m *acmeManager, domain string) {
	kind := v1.ACMECheckKind_ACME_CHECK_KIND_CHALLENGE
	if m.dns01() {
		name := strings.TrimPrefix(e.certSubject(ctx, m, domain), "*.")
		record, err := probeDNS(ctx, m.issuer.DNS01Solver, name)
		if err != nil {
			run.fail(kind, "dns-01 at %s: %v", record, err)
			return
		}
		run.pass(kind, "dns-01 published, confirmed and removed a txt record at %s through the dns provider", record)
		return
	}
	var ways []string
	port := strings.TrimSpace(e.res.System(ctx).GetAcme().GetChallengePort())
	if port != "" && m.challenge != v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_TLS_ALPN_01 {
		note, err := e.challengePortNote(port)
		if err != nil {
			run.fail(kind, "http-01 cannot answer: %v", err)
			return
		}
		ways = append(ways, fmt.Sprintf("http-01 %s and the ca connects to port 80 of %s", note, domain))
	}
	if m.challenge != v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_HTTP_01 {
		ways = append(ways, fmt.Sprintf("tls-alpn-01 answers on the main listener port %s and the ca connects to port 443 of %s", e.listenPort, domain))
	}
	run.skip(kind, "%s, only an order confirms the ca gets through", strings.Join(ways, ", "))
}

// How the cleartext challenge port would answer an order
func (e *Engine) challengePortNote(port string) (string, error) {
	e.mu.Lock()
	running, listenErr := e.challenge != nil, e.challengeErr
	e.mu.Unlock()
	if running {
		return "answers on the challenge listener port " + port, nil
	}
	if listenErr != "" {
		return "", errors.New(listenErr)
	}
	// Without automation an order binds the port itself
	ln, err := net.Listen("tcp", net.JoinHostPort(e.bindHost, port))
	switch {
	case err == nil:
		_ = ln.Close()
		return fmt.Sprintf("binds port %s while an order runs", port), nil
	case errors.Is(err, syscall.EADDRINUSE):
		return fmt.Sprintf("relies on whatever holds port %s passing /.well-known/acme-challenge/ to this instance", port), nil
	}
	return "", fmt.Errorf("port %s cannot be bound: %w", port, err)
}

// Publishes a throwaway record like a real order
func probeDNS(ctx context.Context, solver acmez.Solver, name string) (record string, err error) {
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		return "", err
	}
	probe := acme.Challenge{
		Type:             acme.ChallengeTypeDNS01,
		Token:            hex.EncodeToString(token),
		KeyAuthorization: "distroface-verify." + hex.EncodeToString(token),
		Identifier:       acme.Identifier{Type: "dns", Value: name},
	}
	record = probe.DNS01TXTRecordName()
	if solver == nil {
		return record, fmt.Errorf("no dns provider is configured")
	}
	if err := solver.Present(ctx, probe); err != nil {
		return record, fmt.Errorf("publishing the record failed: %w", err)
	}
	if waiter, ok := solver.(acmez.Waiter); ok {
		if werr := waiter.Wait(ctx, probe); werr != nil {
			err = fmt.Errorf("the record was published but the resolvers never saw it: %w", werr)
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), probeCleanupTimeout)
	defer cancel()
	if cerr := solver.CleanUp(cleanup, probe); cerr != nil && err == nil {
		err = fmt.Errorf("the record was published but removing it failed, delete it by hand: %w", cerr)
	}
	return record, err
}
