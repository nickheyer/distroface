package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/libdns/cloudflare"
	"github.com/libdns/rfc2136"
	"github.com/mholt/acmez/v3"
	"github.com/mholt/acmez/v3/acme"
	"github.com/nickheyer/distroface/internal/settings"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"go.uber.org/zap/exp/zapslog"
	"google.golang.org/protobuf/proto"
)

// Longest one blocking order may run
const issueTimeout = 5 * time.Minute

// Stored pairs served without automation reread this often
const heldTTL = time.Minute

// One acme account at one directory with its challenge setup
type acmeManager struct {
	cfg       *certmagic.Config
	issuer    *certmagic.ACMEIssuer
	challenge v1.ACMEChallengeType
	err       error // Settings no order can succeed with
}

func (m *acmeManager) dns01() bool {
	return m.challenge == v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_DNS_01
}

// Publishing client for a tier's dns block
func dnsProvider(dns *v1.ACMEDNSSettings, instanceAWS bool) (certmagic.DNSProvider, error) {
	switch dns.GetProvider() {
	case v1.DNSProvider_DNS_PROVIDER_RFC2136:
		server := strings.TrimSpace(dns.GetServer())
		if server == "" {
			return nil, fmt.Errorf("rfc2136 dns has no nameserver configured")
		}
		if _, _, err := net.SplitHostPort(server); err != nil {
			server = net.JoinHostPort(server, "53")
		}
		alg := strings.TrimSpace(dns.GetTsigAlgorithm())
		if alg == "" {
			alg = "hmac-sha256"
		}
		return &rfc2136.Provider{
			Server:  server,
			KeyName: strings.TrimSpace(dns.GetTsigKeyName()),
			KeyAlg:  alg,
			Key:     strings.TrimSpace(dns.GetTsigSecret()),
		}, nil
	case v1.DNSProvider_DNS_PROVIDER_CLOUDFLARE:
		token := strings.TrimSpace(dns.GetApiToken())
		if token == "" {
			return nil, fmt.Errorf("cloudflare dns has no api token configured")
		}
		return &cloudflare.Provider{APIToken: token}, nil
	case v1.DNSProvider_DNS_PROVIDER_ROUTE53:
		return route53Provider(dns, instanceAWS)
	}
	return nil, fmt.Errorf("the dns-01 challenge has no dns provider configured")
}

// Dns-01 solver from a tier's dns block
func (e *Engine) dnsSolver(dns *v1.ACMEDNSSettings, instanceAWS bool) (acmez.Solver, error) {
	provider, err := dnsProvider(dns, instanceAWS)
	if err != nil {
		return nil, err
	}
	timeout := time.Duration(dns.GetPropagationTimeoutSeconds()) * time.Second
	if r53, ok := provider.(*route53DNS); ok {
		r53.log = slog.New(zapslog.NewHandler(e.acmeLog.Core()))
		r53.maxWait = max(timeout, route53SyncWait)
	}
	if timeout <= 0 {
		timeout = -1
	}
	var resolvers []string
	for _, r := range dns.GetResolvers() {
		if r = strings.TrimSpace(r); r != "" {
			resolvers = append(resolvers, r)
		}
	}
	return &certmagic.DNS01Solver{DNSManager: certmagic.DNSManager{
		DNSProvider:        provider,
		PropagationTimeout: timeout,
		Resolvers:          resolvers,
		Logger:             e.acmeLog,
	}}, nil
}

// Issuer for one tier's effective settings
func (e *Engine) issuerTemplate(eff *v1.ACMESettings, instanceAWS bool) (certmagic.ACMEIssuer, error) {
	directory := strings.TrimSpace(eff.GetDirectoryUrl())
	if directory == "" {
		directory = certmagic.LetsEncryptProductionCA
	}
	// Caught early so no order dials a non directory
	directoryErr := settings.ACMEDirectoryProblem(directory)
	challenge, challengePort := eff.GetChallenge(), strings.TrimSpace(eff.GetChallengePort())
	tmpl := certmagic.ACMEIssuer{
		CA:         directory,
		TestCA:     directory,
		Email:      strings.TrimSpace(eff.GetEmail()),
		Agreed:     true,
		ListenHost: e.bindHost,
		Logger:     e.acmeLog,
		DisableHTTPChallenge: challengePort == "" ||
			challenge == v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_TLS_ALPN_01,
		DisableTLSALPNChallenge: challenge == v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_HTTP_01,
	}
	// Solvers find our listeners already bound and stand down
	if port, err := strconv.Atoi(challengePort); err == nil {
		tmpl.AltHTTPPort = port
	}
	if port, err := strconv.Atoi(e.listenPort); err == nil {
		tmpl.AltTLSALPNPort = port
	}
	if directoryErr != nil {
		return tmpl, directoryErr
	}
	if id, mac := strings.TrimSpace(eff.GetEabKeyId()), strings.TrimSpace(eff.GetEabHmacKey()); id != "" && mac != "" {
		tmpl.ExternalAccount = &acme.EAB{KeyID: id, MACKey: mac}
	}
	if key := strings.TrimSpace(eff.GetAccountKey()); key != "" {
		keyPEM, err := settings.ACMEAccountKeyPEM(key)
		if err != nil {
			return tmpl, err
		}
		tmpl.AccountKeyPEM = keyPEM
	}
	if bundle := strings.TrimSpace(eff.GetCaBundle()); bundle != "" {
		tmpl.TrustedRoots = x509.NewCertPool()
		if !tmpl.TrustedRoots.AppendCertsFromPEM([]byte(bundle)) {
			return tmpl, fmt.Errorf("the acme ca bundle holds no pem certificate")
		}
	}
	switch challenge {
	case v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_HTTP_01:
		if challengePort == "" {
			return tmpl, fmt.Errorf("the http-01 challenge is selected but the challenge port is empty")
		}
	case v1.ACMEChallengeType_ACME_CHALLENGE_TYPE_DNS_01:
		solver, err := e.dnsSolver(eff.GetDns(), instanceAWS)
		if err != nil {
			return tmpl, err
		}
		tmpl.DNS01Solver = solver
	}
	return tmpl, nil
}

// One acme client per distinct effective account and challenge setup
func (e *Engine) managerFor(eff *v1.ACMESettings, standing settings.ACMEStanding) *acmeManager {
	raw, _ := proto.MarshalOptions{Deterministic: true}.Marshal(eff)
	key := fmt.Sprintf("%s|%t|%t|%s", e.listenPort, standing.Configured, standing.InstanceAWS, raw)

	e.mu.Lock()
	defer e.mu.Unlock()
	if m, ok := e.managers[key]; ok {
		return m
	}
	m := &acmeManager{challenge: eff.GetChallenge()}
	m.cfg = certmagic.New(e.magic, certmagic.Config{
		Storage:  e.storage,
		OnDemand: &certmagic.OnDemandConfig{DecisionFunc: e.onDemandPolicy},
		Logger:   e.acmeLog,
		SubjectTransformer: func(ctx context.Context, name string) string {
			return e.certSubject(ctx, m, name)
		},
	})
	tmpl, err := e.issuerTemplate(eff, standing.InstanceAWS)
	if !standing.Configured {
		err = fmt.Errorf("this scope stores no acme settings and the instance does not share its own, set an account here or have a system admin turn on acme.inheritable")
	}
	m.err = err
	m.issuer = certmagic.NewACMEIssuer(m.cfg, tmpl)
	m.cfg.Issuers = []certmagic.Issuer{m.issuer}
	e.managers[key] = m
	return m
}

// Nil when the directory is this instance
func (e *Engine) tierManager(ctx context.Context, eff *v1.ACMESettings, standing settings.ACMEStanding) *acmeManager {
	if e.selfDirectory(ctx, eff.GetDirectoryUrl()) {
		return nil
	}
	return e.managerFor(eff, standing)
}

// Handshakes order only while automatic issuance is on
func (e *Engine) onDemandPolicy(ctx context.Context, host string) error {
	if !e.ACMEEnabled(ctx) {
		return fmt.Errorf("automatic issuance is off, %q is ordered only on request", host)
	}
	return e.hostPolicy(ctx, host)
}

// System tier account, nil when the directory is ours
func (e *Engine) defaultManager(ctx context.Context) *acmeManager {
	return e.tierManager(ctx, e.res.System(ctx).GetAcme(), settings.ACMEStanding{Configured: true, InstanceAWS: true})
}

// Org or portal account, nil when unreadable
func (e *Engine) scopedManager(ctx context.Context, scope v1.SettingsScopeType, id string) *acmeManager {
	eff, standing, err := e.res.ScopedACME(ctx, scope, id)
	if err != nil {
		return nil
	}
	return e.tierManager(ctx, eff, standing)
}

// Portal tier account over its org and the instance
func (e *Engine) portalManager(ctx context.Context, portalID string) *acmeManager {
	return e.scopedManager(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_PORTAL, portalID)
}

// Org tier account over the instance
func (e *Engine) orgManager(ctx context.Context, orgID string) *acmeManager {
	return e.scopedManager(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG, orgID)
}

// Portal and org claiming host, empty for instance
func (e *Engine) acmeOwner(ctx context.Context, host string) (portalID, orgID string) {
	if portals, err := e.store.ListPortalsByHostname(ctx, host); err == nil {
		for _, p := range portals {
			if p.CertSource == v1.CertSource_CERT_SOURCE_ACME {
				return p.ID, p.OrgID
			}
		}
	}
	if d, err := e.store.GetCertificateDomainByName(ctx, host); err == nil && d != nil && d.OrgID != nil {
		return "", *d.OrgID
	}
	return "", ""
}

// Portal account wins, then org domain, then system
func (e *Engine) managerForHost(ctx context.Context, host string) *acmeManager {
	switch portalID, orgID := e.acmeOwner(ctx, host); {
	case portalID != "":
		return e.portalManager(ctx, portalID)
	case orgID != "":
		return e.orgManager(ctx, orgID)
	}
	return e.defaultManager(ctx)
}

// Approved wildcard its owner may use, empty when none
func (e *Engine) coveringWildcard(ctx context.Context, host string) string {
	_, parent, ok := strings.Cut(host, ".")
	if !ok || strings.HasPrefix(host, "*.") {
		return ""
	}
	d, err := e.store.GetCertificateDomainByName(ctx, "*."+parent)
	if err != nil || d == nil || (!d.Approved && e.policy.RequireApproval(ctx)) {
		return ""
	}
	if d.OrgID != nil && *d.OrgID != "" {
		if _, orgID := e.acmeOwner(ctx, host); orgID != *d.OrgID {
			return ""
		}
	}
	return d.Domain
}

// Covering wildcard under dns-01, otherwise host itself
func (e *Engine) certSubject(ctx context.Context, m *acmeManager, host string) string {
	if !m.dns01() {
		return host
	}
	if wildcard := e.coveringWildcard(ctx, host); wildcard != "" {
		return wildcard
	}
	return host
}

// Validation handshake of a tls-alpn-01 order
func challengeHello(hello *tls.ClientHelloInfo) bool {
	return hello.ServerName != "" && len(hello.SupportedProtos) == 1 &&
		hello.SupportedProtos[0] == acmez.ACMETLS1Protocol
}

type heldPair struct {
	cert    *tls.Certificate // Nil when nothing is stored
	checked time.Time
}

// Stored chain and key, nil when absent
func (e *Engine) loadHeld(ctx context.Context, issuer, subject string) (*tls.Certificate, error) {
	chain, err := e.storage.Load(ctx, certmagic.StorageKeys.SiteCert(issuer, subject))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := e.storage.Load(ctx, certmagic.StorageKeys.SitePrivateKey(issuer, subject))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	pair, err := tls.X509KeyPair(chain, key)
	if err != nil {
		return nil, fmt.Errorf("stored acme certificate for %s is unusable: %w", subject, err)
	}
	if pair.Leaf == nil {
		if pair.Leaf, err = x509.ParseCertificate(pair.Certificate[0]); err != nil {
			return nil, err
		}
	}
	return &pair, nil
}

// Serves what the store holds and never orders
func (e *Engine) heldCertificate(ctx context.Context, m *acmeManager, host string) (*tls.Certificate, error) {
	// Unknown sni never costs a storage read
	if err := e.hostPolicy(ctx, host); err != nil {
		return nil, err
	}
	issuer, subject := m.issuer.IssuerKey(), e.certSubject(ctx, m, host)
	key := issuer + "|" + subject
	e.mu.Lock()
	held, known := e.held[key]
	e.mu.Unlock()
	if !known || time.Since(held.checked) > heldTTL {
		pair, err := e.loadHeld(ctx, issuer, subject)
		// A failed reread keeps serving the last pair
		if err != nil && !known {
			return nil, err
		}
		if err == nil {
			held = heldPair{cert: pair, checked: time.Now()}
			e.mu.Lock()
			e.held[key] = held
			e.mu.Unlock()
		}
	}
	if held.cert == nil {
		return nil, fmt.Errorf("no acme certificate is stored for %q and automatic issuance is off, request one under ACME client", host)
	}
	if expiry := held.cert.Leaf.NotAfter; time.Now().After(expiry) {
		return nil, fmt.Errorf("the stored acme certificate for %q expired %s and automatic issuance is off, request a new one under ACME client", host, expiry.Format("2006-01-02"))
	}
	return held.cert, nil
}

// Next handshake rereads the replaced pair from storage
func (e *Engine) forgetCertificate(issuer, subject string) {
	e.mu.Lock()
	delete(e.held, issuer+"|"+subject)
	e.mu.Unlock()
	e.magic.RemoveManaged([]certmagic.SubjectIssuer{{Subject: subject, IssuerKey: issuer}})
}

// Handshake issuance with the outcome remembered per host
func (e *Engine) acmeCertificate(ctx context.Context, m *acmeManager, hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	host := bareHost(hello.ServerName)
	if !e.ACMEEnabled(ctx) {
		return e.heldCertificate(ctx, m, host)
	}
	if m.err != nil {
		return nil, m.err
	}
	cert, err := m.cfg.GetCertificateWithContext(ctx, hello)
	if err == nil {
		e.clearIssueFailure(host)
		return cert, nil
	}
	// Only policy approved hosts are remembered
	if host != "" && e.hostPolicy(ctx, host) == nil {
		e.recordIssueFailure(host, err)
	}
	return nil, err
}

// Blocks until issued, renewed or failed
func (e *Engine) EnsureCertificate(ctx context.Context, domain string) (*v1.CertificateInfo, error) {
	info, _, err := e.RequestCertificate(ctx, domain, false)
	return info, err
}

// Orders into the store, force replaces a current one
func (e *Engine) RequestCertificate(ctx context.Context, domain string, force bool) (info *v1.CertificateInfo, ordered bool, err error) {
	domain = bareHost(domain)
	if !issuableHost(domain) {
		return nil, false, fmt.Errorf("domain %q is not a publicly issuable hostname", domain)
	}
	m := e.managerForHost(ctx, domain)
	if m == nil {
		return nil, false, fmt.Errorf("the acme directory url points back at this instance, which cannot enroll with its own ca")
	}
	if m.err != nil {
		return nil, false, m.err
	}
	if err := e.hostPolicy(ctx, domain); err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, issueTimeout)
	defer cancel()
	subject := e.certSubject(ctx, m, domain)
	if strings.HasPrefix(subject, "*.") && !m.dns01() {
		return nil, false, fmt.Errorf("wildcard %q needs the dns-01 challenge, a ca validates wildcards no other way", subject)
	}
	before, _ := e.storedLeaf(ctx, m, domain)
	err = m.cfg.ObtainCertSync(ctx, subject)
	if err == nil {
		// A first order is never repeated by force
		err = m.cfg.RenewCertSync(ctx, subject, force && before != nil)
	}
	if err != nil {
		e.recordIssueFailure(domain, err)
		return nil, false, err
	}
	e.clearIssueFailure(domain)
	after, err := e.storedLeaf(ctx, m, domain)
	if err != nil || after == nil {
		return &v1.CertificateInfo{}, false, err
	}
	ordered = before == nil || before.SerialNumber.Cmp(after.SerialNumber) != 0
	if ordered {
		e.forgetCertificate(m.issuer.IssuerKey(), subject)
		e.ready.clear()
	}
	return certInfoFromLeaf(after), ordered, nil
}

// Stored leaf serving the domain, nil when none
func (e *Engine) storedLeaf(ctx context.Context, m *acmeManager, domain string) (*x509.Certificate, error) {
	key := certmagic.StorageKeys.SiteCert(m.issuer.IssuerKey(), e.certSubject(ctx, m, domain))
	data, err := e.store.GetACMECacheEntry(ctx, key)
	if err != nil || data == nil {
		return nil, err
	}
	return firstCertificate(data), nil
}

// Reads the stored chain without triggering issuance
func (e *Engine) CertificateInfo(ctx context.Context, domain string) (*v1.CertificateInfo, error) {
	domain = bareHost(domain)
	info := &v1.CertificateInfo{}
	if e.store == nil {
		return info, nil
	}
	m := e.managerForHost(ctx, domain)
	if m == nil {
		return info, nil
	}
	leaf, err := e.storedLeaf(ctx, m, domain)
	if err != nil || leaf == nil {
		return info, err
	}
	return certInfoFromLeaf(leaf), nil
}

// Rehomes certs the previous client stored under bare hostnames
func (e *Engine) importLegacyCerts(ctx context.Context) {
	if e.legacyImported.Load() {
		return
	}
	keys, err := e.store.ListACMECacheKeys(ctx, "")
	if err != nil {
		return
	}
	e.legacyImported.Store(true)
	for _, key := range keys {
		if strings.Contains(key, "/") {
			continue
		}
		host := strings.TrimSuffix(key, "+rsa")
		// Old account key and challenge tokens have no new home
		if strings.Contains(host, "+") {
			_ = e.store.DeleteACMECacheEntry(ctx, key)
			continue
		}
		m := e.managerForHost(ctx, host)
		if m == nil {
			continue
		}
		data, err := e.store.GetACMECacheEntry(ctx, key)
		if err != nil {
			continue
		}
		var keyPEM, chainPEM []byte
		for rest := data; ; {
			var block *pem.Block
			if block, rest = pem.Decode(rest); block == nil {
				break
			}
			if block.Type == "CERTIFICATE" {
				chainPEM = append(chainPEM, pem.EncodeToMemory(block)...)
			} else {
				keyPEM = append(keyPEM, pem.EncodeToMemory(block)...)
			}
		}
		leaf := firstCertificate(chainPEM)
		issuer := m.issuer.IssuerKey()
		if leaf != nil && len(keyPEM) > 0 && !e.storage.Exists(ctx, certmagic.StorageKeys.SiteCert(issuer, host)) {
			meta, _ := json.Marshal(certmagic.CertificateResource{SANs: leaf.DNSNames})
			for name, value := range map[string][]byte{
				certmagic.StorageKeys.SitePrivateKey(issuer, host): keyPEM,
				certmagic.StorageKeys.SiteCert(issuer, host):       chainPEM,
				certmagic.StorageKeys.SiteMeta(issuer, host):       meta,
			} {
				if err = e.storage.Store(ctx, name, value); err != nil {
					break
				}
			}
			if err != nil {
				e.log.Warn("could not carry over the certificate for %s: %v", host, err)
				continue
			}
			e.log.Info("carried over the acme certificate for %s", host)
		}
		_ = e.store.DeleteACMECacheEntry(ctx, key)
	}
}
