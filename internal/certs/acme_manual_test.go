package certs

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	acmez "github.com/mholt/acmez/v3/acme"
	storage "github.com/nickheyer/distroface/internal/db"
	"github.com/nickheyer/distroface/internal/settings"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"golang.org/x/crypto/acme"
	"google.golang.org/protobuf/proto"
)

func setPrimarySource(t *testing.T, e *Engine, source v1.CertSource) {
	t.Helper()
	seedSystem(t, e.res, &v1.Settings{Tls: &v1.TLSSettings{PrimarySource: source.Enum()}}, "tls.primary_source")
	e.InvalidateLocal()
}

func handshakeFails(t *testing.T, addr, host string) {
	t.Helper()
	conn, err := tls.Dial("tcp", addr, &tls.Config{ServerName: host, InsecureSkipVerify: true})
	if err == nil {
		conn.Close()
		t.Fatalf("handshake for %s served a certificate", host)
	}
}

func checkOf(t *testing.T, resp *v1.VerifyACMEResponse, kind v1.ACMECheckKind) *v1.ACMECheck {
	t.Helper()
	for _, c := range resp.GetChecks() {
		if c.GetKind() == kind {
			return c
		}
	}
	t.Fatalf("verification ran no %v step: %v", kind, resp.GetChecks())
	return nil
}

// A manual order needs neither automation nor the acme source
func TestManualOrderWithoutAutomationOrSource(t *testing.T) {
	for name, challenge := range map[string]v1.ACMEChallengeType{
		"ca picks":    v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_UNSPECIFIED,
		"http-01":     v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_HTTP_01,
		"tls-alpn-01": v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_TLS_ALPN_01,
	} {
		t.Run(name, func(t *testing.T) {
			host := "manual.example.com"
			client, _, addr, rootPEM := newACMEClient(t, host, &v1.ACMESettings{
				Enabled:   proto.Bool(false),
				Challenge: challenge.Enum(),
			}, "acme.challenge")
			ctx := context.Background()
			setPrimarySource(t, client, v1.CertSource_CERT_SOURCE_CONFIG)

			handshakeFails(t, addr, host)
			if cert := client.StoredACMECert(ctx, host); cert != nil {
				t.Fatalf("a handshake ordered %v with automation off", cert)
			}

			info, ordered, err := client.RequestCertificate(ctx, host, false)
			if err != nil {
				t.Fatalf("manual order: %v", err)
			}
			if !ordered || !info.GetIssued() || info.GetSans()[0] != host {
				t.Fatalf("manual order ordered=%v info=%+v", ordered, info)
			}
			if st := client.AppStatus(ctx); st.GetSource() != v1.CertSource_CERT_SOURCE_CONFIG || st.GetAcmeCert() != nil {
				t.Fatalf("manual order changed what serves: %v", st)
			}
			if client.StoredACMECert(ctx, host) == nil {
				t.Fatal("the ordered certificate is not reported as stored")
			}
			handshakeFails(t, addr, host)

			// The stored certificate serves once acme becomes the source
			setPrimarySource(t, client, v1.CertSource_CERT_SOURCE_ACME)
			first := handshakeLeaf(t, addr, host, rootPEM)
			if !first.NotAfter.Truncate(time.Second).Equal(info.GetNotAfter().AsTime()) {
				t.Fatalf("handshake served a certificate expiring %v, stored one expires %v", first.NotAfter, info.GetNotAfter().AsTime())
			}
			if st := client.AppStatus(ctx); st.GetState() != v1.CertState_CERT_STATE_READY {
				t.Fatalf("status with a stored certificate and automation off = %v %v", st.GetState(), st.GetProblems())
			}

			if _, ordered, err := client.RequestCertificate(ctx, host, false); err != nil || ordered {
				t.Fatalf("request with a current certificate ordered=%v err=%v", ordered, err)
			}
			if _, ordered, err := client.RequestCertificate(ctx, host, true); err != nil || !ordered {
				t.Fatalf("forced request ordered=%v err=%v", ordered, err)
			}
			if second := handshakeLeaf(t, addr, host, rootPEM); second.SerialNumber.Cmp(first.SerialNumber) == 0 {
				t.Fatal("handshake still serves the certificate the forced order replaced")
			}
		})
	}
}

// Automation on, a forced order replaces what handshakes serve
func TestForcedReissueReplacesServedCertificate(t *testing.T) {
	host := "forced.example.com"
	client, _, addr, rootPEM := newACMEClient(t, host, nil)
	ctx := context.Background()

	first := handshakeLeaf(t, addr, host, rootPEM)
	if _, ordered, err := client.RequestCertificate(ctx, host, false); err != nil || ordered {
		t.Fatalf("request with a current certificate ordered=%v err=%v", ordered, err)
	}
	if _, ordered, err := client.RequestCertificate(ctx, host, true); err != nil || !ordered {
		t.Fatalf("forced request ordered=%v err=%v", ordered, err)
	}
	if second := handshakeLeaf(t, addr, host, rootPEM); second.SerialNumber.Cmp(first.SerialNumber) == 0 {
		t.Fatal("handshake still serves the certificate the forced order replaced")
	}
}

// Without automation a handshake never orders
func TestHandshakeNeverOrdersWithoutAutomation(t *testing.T) {
	host := "idle.example.com"
	client, _, addr, _ := newACMEClient(t, host, &v1.ACMESettings{Enabled: proto.Bool(false)})
	ctx := context.Background()

	handshakeFails(t, addr, host)
	if cert := client.StoredACMECert(ctx, host); cert != nil {
		t.Fatalf("a handshake ordered %v with automation off", cert)
	}
	st := client.AppStatus(ctx)
	if st.GetState() != v1.CertState_CERT_STATE_PENDING || !strings.Contains(strings.Join(st.GetProblems(), " "), "automatic issuance is off") {
		t.Fatalf("status = %v %v", st.GetState(), st.GetProblems())
	}
	client.renewSweep(ctx)
	if cert := client.StoredACMECert(ctx, host); cert != nil {
		t.Fatalf("the sweep ordered %v with automation off", cert)
	}

	// Expired stored certificate reads as broken, not renewing
	putIssuedCert(t, client, host, selfSignedPEM(t, host, time.Now().Add(-time.Hour)))
	st = client.AppStatus(ctx)
	if st.GetState() != v1.CertState_CERT_STATE_ERROR || !strings.Contains(strings.Join(st.GetProblems(), " "), "expired") {
		t.Fatalf("status with an expired certificate = %v %v", st.GetState(), st.GetProblems())
	}
}

// Reported failure, an account url stored as directory
func TestAccountURLAsDirectoryNeverDials(t *testing.T) {
	host := "registry.example.com"
	client, _, addr, _ := newACMEClient(t, host, nil)
	ctx := context.Background()
	seedSystem(t, client.res, &v1.Settings{Acme: &v1.ACMESettings{
		DirectoryUrl: proto.String("https://acme-v02.api.letsencrypt.org/acme/acct/3130609222"),
	}}, "acme.directory_url")
	client.InvalidateLocal()

	if _, err := client.EnsureCertificate(ctx, host); err == nil || !strings.Contains(err.Error(), "is the url of an account") {
		t.Fatalf("order against an account url = %v", err)
	}
	handshakeFails(t, addr, host)
	st := client.AppStatus(ctx)
	if st.GetState() != v1.CertState_CERT_STATE_ERROR || !strings.Contains(strings.Join(st.GetProblems(), " "), "is the url of an account") {
		t.Fatalf("status hides the account url: %v %v", st.GetState(), st.GetProblems())
	}
	resp := client.VerifyACME(ctx, host)
	if resp.GetOk() || checkOf(t, resp, v1.ACMECheckKind_ACME_CHECK_KIND_SETTINGS).GetState() != v1.ACMECheckState_ACME_CHECK_STATE_FAILED {
		t.Fatalf("verification passed an account url: %v", resp.GetChecks())
	}
	if c := checkOf(t, resp, v1.ACMECheckKind_ACME_CHECK_KIND_DIRECTORY); c.GetState() != v1.ACMECheckState_ACME_CHECK_STATE_SKIPPED {
		t.Fatalf("directory step dialed an account url: %v", c)
	}
}

func TestVerifyACME(t *testing.T) {
	const (
		passed  = v1.ACMECheckState_ACME_CHECK_STATE_PASSED
		failed  = v1.ACMECheckState_ACME_CHECK_STATE_FAILED
		skipped = v1.ACMECheckState_ACME_CHECK_STATE_SKIPPED

		settingsKind  = v1.ACMECheckKind_ACME_CHECK_KIND_SETTINGS
		directoryKind = v1.ACMECheckKind_ACME_CHECK_KIND_DIRECTORY
		accountKind   = v1.ACMECheckKind_ACME_CHECK_KIND_ACCOUNT
		challengeKind = v1.ACMECheckKind_ACME_CHECK_KIND_CHALLENGE
	)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	host := "verify.example.com"
	// Automation off and another source, verification needs neither
	client, ca, _, _ := newACMEClient(t, host, &v1.ACMESettings{Enabled: proto.Bool(false)})
	ctx := context.Background()
	setPrimarySource(t, client, v1.CertSource_CERT_SOURCE_CONFIG)
	directory := client.res.System(ctx).GetAcme().GetDirectoryUrl()

	resp := client.VerifyACME(ctx, host)
	if !resp.GetOk() || resp.GetHostname() != host || resp.GetDirectoryUrl() != directory {
		t.Fatalf("verification of a working setup = %v", resp)
	}
	for kind, want := range map[v1.ACMECheckKind]v1.ACMECheckState{
		settingsKind: passed, directoryKind: passed, accountKind: skipped, challengeKind: skipped,
	} {
		if c := checkOf(t, resp, kind); c.GetState() != want {
			t.Errorf("%v = %v (%s), want %v", kind, c.GetState(), c.GetDetail(), want)
		}
	}
	if cert := client.StoredACMECert(ctx, host); cert != nil {
		t.Fatalf("verification ordered %v", cert)
	}

	// Unknown key fails the account step
	seedSystem(t, client.res, &v1.Settings{Acme: &v1.ACMESettings{
		AccountKey: proto.String(base64.StdEncoding.EncodeToString(der)),
	}}, "acme.account_key")
	client.InvalidateLocal()
	resp = client.VerifyACME(ctx, host)
	if c := checkOf(t, resp, accountKind); resp.GetOk() || c.GetState() != failed || !strings.Contains(c.GetDetail(), "accountDoesNotExist") {
		t.Fatalf("unknown account key = ok %v, %v", resp.GetOk(), c)
	}

	thumbprint, err := acme.JWKThumbprint(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	coord := func(n *big.Int) string { return base64.RawURLEncoding.EncodeToString(n.FillBytes(make([]byte, 32))) }
	jwk := fmt.Sprintf(`{"crv":"P-256","kty":"EC","x":"%s","y":"%s"}`, coord(key.X), coord(key.Y))
	if err := ca.store.CreateACMEAccount(ctx, &storage.ACMEAccount{ID: thumbprint, PublicKeyJSON: jwk, Contacts: "[]", Status: "valid"}); err != nil {
		t.Fatal(err)
	}
	resp = client.VerifyACME(ctx, host)
	if c := checkOf(t, resp, accountKind); !resp.GetOk() || c.GetState() != passed || !strings.Contains(c.GetDetail(), thumbprint) {
		t.Fatalf("registered account key = ok %v, %v", resp.GetOk(), c)
	}

	// A reachable url that serves no directory document
	seedSystem(t, client.res, &v1.Settings{Acme: &v1.ACMESettings{
		DirectoryUrl: proto.String(strings.TrimSuffix(directory, "/acme/directory") + "/acme/nothing-here"),
	}}, "acme.directory_url")
	client.InvalidateLocal()
	resp = client.VerifyACME(ctx, host)
	if c := checkOf(t, resp, directoryKind); resp.GetOk() || c.GetState() != failed || !strings.Contains(c.GetDetail(), "not the directory document") {
		t.Fatalf("non directory url = ok %v, %v", resp.GetOk(), c)
	}
	if c := checkOf(t, resp, accountKind); c.GetState() != skipped {
		t.Fatalf("account step ran without a directory: %v", c)
	}

	// A hostname nothing configures is refused before any dial
	resp = client.VerifyACME(ctx, "stranger.example.com")
	if c := checkOf(t, resp, settingsKind); resp.GetOk() || c.GetState() != failed {
		t.Fatalf("unconfigured host = ok %v, %v", resp.GetOk(), c)
	}
}

type fakeSolver struct {
	presentErr, waitErr, cleanErr error
	calls                         []string
	record                        string
}

func (f *fakeSolver) Present(_ context.Context, c acmez.Challenge) error {
	f.calls = append(f.calls, "present")
	f.record = c.DNS01TXTRecordName()
	return f.presentErr
}

func (f *fakeSolver) Wait(context.Context, acmez.Challenge) error {
	f.calls = append(f.calls, "wait")
	return f.waitErr
}

func (f *fakeSolver) CleanUp(context.Context, acmez.Challenge) error {
	f.calls = append(f.calls, "cleanup")
	return f.cleanErr
}

func TestProbeDNS(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		solver *fakeSolver
		calls  string
		want   string
	}{
		"published and removed": {&fakeSolver{}, "present wait cleanup", ""},
		"publish refused":       {&fakeSolver{presentErr: errors.New("AccessDenied")}, "present", "AccessDenied"},
		"never propagates":      {&fakeSolver{waitErr: errors.New("timed out")}, "present wait cleanup", "never saw it"},
		"left behind":           {&fakeSolver{cleanErr: errors.New("throttled")}, "present wait cleanup", "delete it by hand"},
	} {
		t.Run(name, func(t *testing.T) {
			record, err := probeDNS(ctx, tc.solver, "eng.example.com")
			if record != "_acme-challenge.eng.example.com" || tc.solver.record != record {
				t.Errorf("probe record %q, solver saw %q", record, tc.solver.record)
			}
			if got := strings.Join(tc.solver.calls, " "); got != tc.calls {
				t.Errorf("solver calls %q, want %q", got, tc.calls)
			}
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error %v, want one naming %q", err, tc.want)
			}
		})
	}
	if _, err := probeDNS(ctx, nil, "eng.example.com"); err == nil {
		t.Error("a missing provider passed the probe")
	}
}

// Dns-01 verification publishes through the configured provider
func TestVerifyChallengeDNS01(t *testing.T) {
	store := newTestStore(t)
	res := settings.NewResolver(store, nil)
	seedSystem(t, res, &v1.Settings{
		Server: &v1.ServerSettings{PublicHostname: proto.String("registry.eng.example.com")},
		Acme: &v1.ACMESettings{
			Challenge: v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_DNS_01.Enum(),
			Dns: &v1.ACMEDNSSettings{
				Provider: v1.DNSProvider_DNS_PROVIDER_CLOUDFLARE.Enum(),
				ApiToken: proto.String("token"),
			},
		},
	}, "server.public_hostname", "acme.challenge", "acme.dns.provider", "acme.dns.api_token")
	e := newTestEngine(t, store, res, "", "")
	ctx := context.Background()
	approveDomain(t, e, "*.eng.example.com")

	m := e.managerForHost(ctx, "registry.eng.example.com")
	if m == nil || m.err != nil {
		t.Fatalf("no usable manager with automation off: %v", m)
	}
	solver := &fakeSolver{}
	m.issuer.DNS01Solver = solver
	run := &verifyRun{resp: &v1.VerifyACMEResponse{}}
	e.verifyChallenge(ctx, run, m, "registry.eng.example.com")

	c := checkOf(t, run.resp, v1.ACMECheckKind_ACME_CHECK_KIND_CHALLENGE)
	if c.GetState() != v1.ACMECheckState_ACME_CHECK_STATE_PASSED || solver.record != "_acme-challenge.eng.example.com" {
		t.Fatalf("dns-01 check %v at %q", c, solver.record)
	}
}
