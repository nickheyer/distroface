package certs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"regexp"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"github.com/nickheyer/distroface/internal/admin"
	"github.com/nickheyer/distroface/internal/auth"
	storage "github.com/nickheyer/distroface/internal/db"
	"github.com/nickheyer/distroface/internal/db/stores"
	"github.com/nickheyer/distroface/internal/rbac"
	"github.com/nickheyer/distroface/internal/settings"
	"github.com/nickheyer/distroface/pkg/logger"
	"github.com/nickheyer/distroface/pkg/pages"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"github.com/nickheyer/distroface/pkg/proto/distroface/v1/distrofacev1connect"
	"google.golang.org/protobuf/types/known/timestamppb"
)

var _ distrofacev1connect.CertificateServiceHandler = (*Service)(nil)

// Lowercase host, no port
var domainRegex = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)

// Engine is always constructed, cert material is runtime managed
type Service struct {
	store    *stores.Store
	enforcer *rbac.Enforcer
	engine   *Engine
	res      *settings.Resolver
	log      *logger.Logger
	// Failed acme attempts burn shared ca quota, cap issuance per org
	orgIssue *admin.Limiter
	// Dry runs still dial directory and dns provider
	orgVerify *admin.Limiter
}

func NewService(store *stores.Store, enforcer *rbac.Enforcer, engine *Engine, res *settings.Resolver, log *logger.Logger) *Service {
	return &Service{
		store:     store,
		enforcer:  enforcer,
		engine:    engine,
		res:       res,
		log:       log,
		orgIssue:  admin.NewLimiter(5, time.Hour),
		orgVerify: admin.NewLimiter(20, time.Hour),
	}
}

func (s *Service) isSystemAdmin(ctx context.Context) bool {
	user := auth.UserFromContext(ctx)
	if user == nil {
		return false
	}
	allowed, _ := s.enforcer.Enforce(user.Roles, rbac.ResourceSettings, rbac.ActionManage, "*")
	return allowed
}

// System scope needs settings manage, only wildcard admins pass
func (s *Service) requireSystemAdmin(ctx context.Context) error {
	if auth.UserFromContext(ctx) == nil {
		return connect.NewError(connect.CodeUnauthenticated, "")
	}
	if !s.isSystemAdmin(ctx) {
		return connect.NewError(connect.CodePermissionDenied, "")
	}
	return nil
}

// Resolves the org, caller needs global org-manage or owner/admin membership
func (s *Service) requireOrgAdmin(ctx context.Context, orgID string) (*storage.Organization, error) {
	user := auth.UserFromContext(ctx)
	if user == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, "")
	}
	org, err := s.store.GetOrganizationByID(ctx, orgID)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if org == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	canManage, _ := s.enforcer.Enforce(user.Roles, rbac.ResourceOrganizations, rbac.ActionManage, org.ID)
	if !canManage {
		member, _ := s.store.GetOrgMember(ctx, org.ID, user.ID)
		if member == nil || (member.Role != storage.OrgRoleOwner && member.Role != storage.OrgRoleAdmin) {
			return nil, connect.NewError(connect.CodePermissionDenied, "")
		}
	}
	return org, nil
}

// Row level gate, org rows accept their org admins, the rest need system
func (s *Service) requireDomainAdmin(ctx context.Context, record *storage.CertificateDomain) error {
	if record.OrgID != nil && !s.isSystemAdmin(ctx) {
		_, err := s.requireOrgAdmin(ctx, *record.OrgID)
		return err
	}
	return s.requireSystemAdmin(ctx)
}

// Cert details a handshake for domain would observe, any source
func (s *Service) servingCertProto(ctx context.Context, domain string) *v1.CertificateInfo {
	if s.engine == nil {
		return nil
	}
	return s.engine.ServingCertInfo(ctx, domain)
}

func (s *Service) domainToProto(ctx context.Context, d *storage.CertificateDomain, orgName string) *v1.CertificateDomain {
	orgID := ""
	if d.OrgID != nil {
		orgID = *d.OrgID
	}
	return &v1.CertificateDomain{
		Id:         d.ID,
		Domain:     d.Domain,
		Scope:      d.Scope,
		OrgId:      orgID,
		OrgName:    orgName,
		CreatedBy:  d.CreatedBy,
		CreatedAt:  timestamppb.New(d.CreatedAt),
		Cert:       s.servingCertProto(ctx, d.Domain),
		Approved:   d.Approved,
		ApprovedBy: d.ApprovedBy,
	}
}

// Resolves and authorizes a tls material target by scope
func (s *Service) resolveCertTarget(ctx context.Context, scope v1.TLSScope, orgID, portalID string) (*storage.TLSCertificate, error) {
	target := &storage.TLSCertificate{Scope: scope}
	switch scope {
	case v1.TLSScope_TLS_SCOPE_APP, v1.TLSScope_TLS_SCOPE_APP_CA:
		if err := s.requireSystemAdmin(ctx); err != nil {
			return nil, err
		}
	case v1.TLSScope_TLS_SCOPE_ORG, v1.TLSScope_TLS_SCOPE_ORG_CA:
		org, err := s.requireOrgAdmin(ctx, orgID)
		if err != nil {
			return nil, err
		}
		target.OrgID = org.ID
	case v1.TLSScope_TLS_SCOPE_PORTAL:
		portal, err := s.store.GetRegistryPortal(ctx, portalID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if portal == nil {
			return nil, connect.Errorf(connect.CodeNotFound, "portal not found")
		}
		org, err := s.requireOrgAdmin(ctx, portal.OrgID)
		if err != nil {
			return nil, err
		}
		target.OrgID = org.ID
		target.PortalID = portal.ID
	default:
		return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid scope %v", scope)
	}
	return target, nil
}

func (s *Service) UploadTLSCertificate(ctx context.Context, req *v1.UploadTLSCertificateRequest) (*v1.UploadTLSCertificateResponse, error) {
	msg := req
	target, err := s.resolveCertTarget(ctx, msg.Scope, msg.OrgId, msg.PortalId)
	if err != nil {
		return nil, err
	}
	if _, err := tls.X509KeyPair([]byte(msg.CertPem), []byte(msg.KeyPem)); err != nil {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid certificate or key: %v", err)
	}
	isCAScope := target.Scope == v1.TLSScope_TLS_SCOPE_ORG_CA || target.Scope == v1.TLSScope_TLS_SCOPE_APP_CA
	if isCAScope {
		if err := ValidateCABundle([]byte(msg.CertPem)); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
		}
	}
	target.CertPEM = msg.CertPem
	target.KeyPEM = msg.KeyPem
	if user := auth.UserFromContext(ctx); user != nil {
		target.CreatedBy = user.Username
	}
	if err := s.store.SaveTLSCertificate(ctx, target); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.log.Info("tls material uploaded: scope %v org %s portal %s", target.Scope, target.OrgID, target.PortalID)
	// A reimported root re-derives the acme issuer and flags orphans
	if target.Scope == v1.TLSScope_TLS_SCOPE_APP_CA {
		s.reconcileRoot(ctx)
	} else {
		s.engine.Invalidate()
	}

	return &v1.UploadTLSCertificateResponse{
		Info: materialInfo(target, isCAScope),
	}, nil
}

func (s *Service) DeleteTLSCertificate(ctx context.Context, req *v1.DeleteTLSCertificateRequest) (*v1.DeleteTLSCertificateResponse, error) {
	msg := req
	target, err := s.resolveCertTarget(ctx, msg.Scope, msg.OrgId, msg.PortalId)
	if err != nil {
		return nil, err
	}
	// Removing the root strands every intermediate that chains to it
	if target.Scope == v1.TLSScope_TLS_SCOPE_APP_CA {
		if deps := s.engine.OrgICADependents(ctx); len(deps) > 0 {
			return nil, connect.Errorf(connect.CodeFailedPrecondition,
				"%d organization intermediate cas chain to this root, re-issue or remove them first", len(deps))
		}
	}
	if err := s.store.DeleteTLSCertificate(ctx, target.Scope, target.OrgID, target.PortalID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	// The acme issuer is derived from the root, drop it to re-mint later
	if target.Scope == v1.TLSScope_TLS_SCOPE_APP_CA {
		_ = s.store.DeleteTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_ACME_CA, "", "")
	}
	s.engine.Invalidate()
	s.log.Info("tls material removed: scope %v org %s portal %s", target.Scope, target.OrgID, target.PortalID)

	return &v1.DeleteTLSCertificateResponse{}, nil
}

func (s *Service) GetTLSMaterial(ctx context.Context, req *v1.GetTLSMaterialRequest) (*v1.GetTLSMaterialResponse, error) {
	msg := req
	resp := &v1.GetTLSMaterialResponse{}

	if msg.OrgId == "" {
		if err := s.requireSystemAdmin(ctx); err != nil {
			return nil, err
		}
		app, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_APP, "", "")
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		resp.AppCert = materialInfo(app, false)
		appCA, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_APP_CA, "", "")
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		resp.AppCa = materialInfo(appCA, true)
		return resp, nil
	}

	org, err := s.requireOrgAdmin(ctx, msg.OrgId)
	if err != nil {
		return nil, err
	}
	orgCert, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_ORG, org.ID, "")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp.OrgCert = materialInfo(orgCert, false)
	orgCA, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_ORG_CA, org.ID, "")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp.OrgCa = materialInfo(orgCA, true)
	// Flag an intermediate that no longer chains to the current root
	if orgCA != nil && resp.OrgCa != nil {
		resp.OrgCa.Orphaned = s.engine.Orphaned(ctx, orgCA.CertPEM)
	}
	// Orgs only learn whether an ica can be issued, never the root key material
	if appCA, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_APP_CA, "", ""); err == nil && appCA != nil {
		resp.AppCaExists = true
	}

	if msg.PortalId != "" {
		portal, err := s.store.GetRegistryPortal(ctx, msg.PortalId)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if portal == nil || portal.OrgID != org.ID {
			return nil, connect.Errorf(connect.CodeNotFound, "portal not found")
		}
		portalCert, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_PORTAL, org.ID, portal.ID)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		resp.PortalCert = materialInfo(portalCert, false)
	}
	return resp, nil
}

func (s *Service) GenerateOrgCA(ctx context.Context, req *v1.GenerateOrgCARequest) (*v1.GenerateOrgCAResponse, error) {
	org, err := s.requireOrgAdmin(ctx, req.OrgId)
	if err != nil {
		return nil, err
	}
	cn := strings.TrimSpace(req.CommonName)
	if cn == "" {
		cn = org.Name
	}
	certPEM, keyPEM, err := GenerateCA(cn)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	record := &storage.TLSCertificate{
		Scope:   v1.TLSScope_TLS_SCOPE_ORG_CA,
		OrgID:   org.ID,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
	}
	if user := auth.UserFromContext(ctx); user != nil {
		record.CreatedBy = user.Username
	}
	if err := s.store.SaveTLSCertificate(ctx, record); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.engine.Invalidate()
	s.log.Info("org ca generated: %s (org %s)", cn, org.Name)

	return &v1.GenerateOrgCAResponse{OrgCa: materialInfo(record, true)}, nil
}

func (s *Service) GenerateAppCA(ctx context.Context, req *v1.GenerateAppCARequest) (*v1.GenerateAppCAResponse, error) {
	if err := s.requireSystemAdmin(ctx); err != nil {
		return nil, err
	}
	cn := strings.TrimSpace(req.CommonName)
	if cn == "" {
		// A distinct name avoids colliding with minted leaf hostnames
		cn = "DistroFace Instance Root CA"
	}
	certPEM, keyPEM, err := GenerateRootCA(cn)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	record := &storage.TLSCertificate{
		Scope:   v1.TLSScope_TLS_SCOPE_APP_CA,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
	}
	if user := auth.UserFromContext(ctx); user != nil {
		record.CreatedBy = user.Username
	}
	if err := s.store.SaveTLSCertificate(ctx, record); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.log.Info("instance root ca generated: %s", cn)
	s.reconcileRoot(ctx)

	return &v1.GenerateAppCAResponse{AppCa: materialInfo(record, true)}, nil
}

// Re-mints the acme issuer and warns about org intermediates orphaned
// by a rotated or reimported instance root
func (s *Service) reconcileRoot(ctx context.Context) {
	if orphaned := s.engine.ReconcileAppCADependents(ctx); len(orphaned) > 0 {
		s.log.Warn("instance root changed, %d org intermediate cas no longer chain and need re-issue: %v", len(orphaned), orphaned)
	}
}

func (s *Service) IssueOrgICA(ctx context.Context, req *v1.IssueOrgICARequest) (*v1.IssueOrgICAResponse, error) {
	org, err := s.requireOrgAdmin(ctx, req.OrgId)
	if err != nil {
		return nil, err
	}
	root, err := s.store.GetTLSCertificate(ctx, v1.TLSScope_TLS_SCOPE_APP_CA, "", "")
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if root == nil {
		return nil, connect.Errorf(connect.CodeFailedPrecondition, "the instance has no root ca, ask a system administrator to create one")
	}
	cn := strings.TrimSpace(req.CommonName)
	if cn == "" {
		cn = org.Name
	}
	certPEM, keyPEM, err := IssueICA(root.CertPEM, root.KeyPEM, cn)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	record := &storage.TLSCertificate{
		Scope:   v1.TLSScope_TLS_SCOPE_ORG_CA,
		OrgID:   org.ID,
		CertPEM: certPEM,
		KeyPEM:  keyPEM,
	}
	if user := auth.UserFromContext(ctx); user != nil {
		record.CreatedBy = user.Username
	}
	if err := s.store.SaveTLSCertificate(ctx, record); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.engine.Invalidate()
	s.log.Info("org ica issued from instance root: %s (org %s)", cn, org.Name)

	return &v1.IssueOrgICAResponse{OrgCa: materialInfo(record, true)}, nil
}

func (s *Service) SignCSR(ctx context.Context, req *v1.SignCSRRequest) (*v1.SignCSRResponse, error) {
	block, _ := pem.Decode([]byte(req.CsrPem))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "expected a pem certificate request")
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid csr: %w", err).Error())
	}
	if err := csr.CheckSignature(); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("csr signature invalid: %w", err).Error())
	}

	orgID := ""
	if req.OrgId == "" {
		if err := s.requireSystemAdmin(ctx); err != nil {
			return nil, err
		}
	} else {
		org, err := s.requireOrgAdmin(ctx, req.OrgId)
		if err != nil {
			return nil, err
		}
		orgID = org.ID
	}

	sans := csrSANs(csr)
	if len(sans) == 0 {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "csr has no subject names")
	}
	signed, err := s.engine.SignServerCert(ctx, orgID, csr.PublicKey, sans, int(req.ValidityDays))
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
	}
	if user := auth.UserFromContext(ctx); user != nil {
		s.log.Info("csr signed for %v by %s (org %q)", sans, user.Username, req.OrgId)
	}
	return &v1.SignCSRResponse{
		CertPem: signed.CertPEM,
		Cert:    certInfoFromLeaf(signed.Leaf),
	}, nil
}

// Union of the csr common name and dns sans
func csrSANs(csr *x509.CertificateRequest) []string {
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	if csr.Subject.CommonName != "" {
		add(csr.Subject.CommonName)
	}
	for _, d := range csr.DNSNames {
		add(d)
	}
	for _, ip := range csr.IPAddresses {
		add(ip.String())
	}
	return out
}

func (s *Service) GetCertStatus(ctx context.Context, req *v1.GetCertStatusRequest) (*v1.GetCertStatusResponse, error) {
	msg := req
	if msg.OrgId == "" {
		if err := s.requireSystemAdmin(ctx); err != nil {
			return nil, err
		}
		st := s.engine.AppStatus(ctx)
		st.StoredAcmeCert = s.engine.StoredACMECert(ctx, s.engine.primaryHost(ctx))
		return st, nil
	}
	org, err := s.requireOrgAdmin(ctx, msg.OrgId)
	if err != nil {
		return nil, err
	}
	if msg.PortalId == "" {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "portal_id required with org_id")
	}
	portal, err := s.store.GetRegistryPortal(ctx, msg.PortalId)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if portal == nil || portal.OrgID != org.ID {
		return nil, connect.Errorf(connect.CodeNotFound, "portal not found")
	}
	st := s.engine.PortalStatus(ctx, portal)
	st.StoredAcmeCert = s.engine.StoredACMECert(ctx, portal.Hostname)
	return st, nil
}

func (s *Service) ListCertificateDomains(ctx context.Context, req *v1.ListCertificateDomainsRequest) (*v1.ListCertificateDomainsResponse, error) {
	resp := &v1.ListCertificateDomainsResponse{}
	limit, offset := pages.Parse(req.Page)
	q := pages.ParseQuery(req.Page)
	if err := stores.CertDomainsQuery.Validate(q); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	if req.OrgId != "" {
		org, err := s.requireOrgAdmin(ctx, req.OrgId)
		if err != nil {
			return nil, err
		}
		domains, total, err := s.store.ListCertificateDomainsByOrg(ctx, org.ID, q, req.PendingOnly, limit, offset)
		if err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		for _, d := range domains {
			resp.Domains = append(resp.Domains, s.domainToProto(ctx, d, org.Name))
		}
		resp.Page = pages.Info(offset, limit, total)
		return resp, nil
	}

	if err := s.requireSystemAdmin(ctx); err != nil {
		return nil, err
	}
	domains, total, err := s.store.ListCertificateDomains(ctx, q, req.Scope, req.PendingOnly, limit, offset)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	for _, d := range domains {
		orgName := ""
		if d.Org != nil {
			orgName = d.Org.Name
		}
		resp.Domains = append(resp.Domains, s.domainToProto(ctx, d, orgName))
	}
	resp.Page = pages.Info(offset, limit, total)
	return resp, nil
}

func (s *Service) AddCertificateDomain(ctx context.Context, req *v1.AddCertificateDomainRequest) (*v1.AddCertificateDomainResponse, error) {
	domain := bareHost(req.Domain)
	if domain == "" || !domainRegex.MatchString(domain) {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "invalid domain")
	}
	if err := s.engine.Policy().Blocked(ctx, domain); err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err.Error()).WithCause(err)
	}

	record := &storage.CertificateDomain{Domain: domain}
	orgName := ""
	if req.OrgId == "" {
		// Instance level registration, always approved
		if err := s.requireSystemAdmin(ctx); err != nil {
			return nil, err
		}
		record.Scope = v1.CertificateDomainScope_CERTIFICATE_DOMAIN_SCOPE_SYSTEM
	} else {
		org, err := s.requireOrgAdmin(ctx, req.OrgId)
		if err != nil {
			return nil, err
		}
		record.Scope = v1.CertificateDomainScope_CERTIFICATE_DOMAIN_SCOPE_ORG
		record.OrgID = &org.ID
		orgName = org.Name
	}

	existing, err := s.store.GetCertificateDomainByName(ctx, domain)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if existing != nil {
		return nil, connect.Errorf(connect.CodeAlreadyExists, "domain already registered")
	}

	user := auth.UserFromContext(ctx)
	if user != nil {
		record.CreatedBy = user.Username
	}
	// Org registrations wait for approval unless a system admin made them
	if s.isSystemAdmin(ctx) {
		record.Approved = true
		if user != nil {
			record.ApprovedBy = user.Username
		}
	}
	if err := s.store.CreateCertificateDomain(ctx, record); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.log.Info("certificate domain registered: %s (scope %v approved %v)", domain, record.Scope, record.Approved)

	return &v1.AddCertificateDomainResponse{Domain: s.domainToProto(ctx, record, orgName)}, nil
}

func (s *Service) RemoveCertificateDomain(ctx context.Context, req *v1.RemoveCertificateDomainRequest) (*v1.RemoveCertificateDomainResponse, error) {
	record, err := s.store.GetCertificateDomain(ctx, req.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if record == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	if err := s.requireDomainAdmin(ctx, record); err != nil {
		return nil, err
	}

	if err := s.store.DeleteCertificateDomain(ctx, record.ID); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	s.log.Info("certificate domain removed: %s", record.Domain)

	return &v1.RemoveCertificateDomainResponse{}, nil
}

func (s *Service) BulkRemoveCertificateDomains(ctx context.Context, req *v1.BulkRemoveCertificateDomainsRequest) (*v1.BulkRemoveCertificateDomainsResponse, error) {
	if len(req.Ids) == 0 {
		return nil, connect.Errorf(connect.CodeInvalidArgument, "no domain ids provided")
	}
	records, err := s.store.GetCertificateDomainsByIDs(ctx, req.Ids)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	byID := make(map[string]*storage.CertificateDomain, len(records))
	for _, r := range records {
		byID[r.ID] = r
	}

	resp := &v1.BulkRemoveCertificateDomainsResponse{}
	adminByOrg := map[string]bool{}
	var deleteIDs []string
	for _, id := range req.Ids {
		record := byID[id]
		if record == nil {
			resp.Errors = append(resp.Errors, &v1.BulkOperationError{Id: id, Error: "domain not found"})
			continue
		}
		allowed := s.isSystemAdmin(ctx)
		if !allowed && record.OrgID != nil {
			orgID := *record.OrgID
			if _, cached := adminByOrg[orgID]; !cached {
				_, err := s.requireOrgAdmin(ctx, orgID)
				adminByOrg[orgID] = err == nil
			}
			allowed = adminByOrg[orgID]
		}
		if !allowed {
			resp.Errors = append(resp.Errors, &v1.BulkOperationError{Id: id, Error: "permission denied"})
			continue
		}
		deleteIDs = append(deleteIDs, id)
	}
	if err := s.store.DeleteCertificateDomains(ctx, deleteIDs); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	resp.RemovedCount = int32(len(deleteIDs))
	if len(deleteIDs) > 0 {
		s.log.Info("certificate domains removed: %d", len(deleteIDs))
	}
	return resp, nil
}

func (s *Service) ApproveCertificateDomain(ctx context.Context, req *v1.ApproveCertificateDomainRequest) (*v1.ApproveCertificateDomainResponse, error) {
	if err := s.requireSystemAdmin(ctx); err != nil {
		return nil, err
	}
	record, err := s.store.GetCertificateDomain(ctx, req.Id)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
	}
	if record == nil {
		return nil, connect.NewError(connect.CodeNotFound, "")
	}
	if !record.Approved {
		record.Approved = true
		if user := auth.UserFromContext(ctx); user != nil {
			record.ApprovedBy = user.Username
		}
		if err := s.store.UpdateCertificateDomain(ctx, record); err != nil {
			return nil, connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		s.log.Info("certificate domain approved: %s (by %s)", record.Domain, record.ApprovedBy)
	}
	orgName := ""
	if record.Org != nil {
		orgName = record.Org.Name
	}
	return &v1.ApproveCertificateDomainResponse{Domain: s.domainToProto(ctx, record, orgName)}, nil
}

// Hostname and owning org behind a target
func (s *Service) acmeTarget(ctx context.Context, domainID, portalID string) (domain, orgID string, err error) {
	switch {
	case domainID != "":
		record, err := s.store.GetCertificateDomain(ctx, domainID)
		if err != nil {
			return "", "", connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if record == nil {
			return "", "", connect.Errorf(connect.CodeNotFound, "domain not found")
		}
		if err := s.requireDomainAdmin(ctx, record); err != nil {
			return "", "", err
		}
		domain = record.Domain
		if record.OrgID != nil {
			orgID = *record.OrgID
		}
	case portalID != "":
		portal, err := s.store.GetRegistryPortal(ctx, portalID)
		if err != nil {
			return "", "", connect.NewError(connect.CodeInternal, err.Error()).WithCause(err)
		}
		if portal == nil {
			return "", "", connect.Errorf(connect.CodeNotFound, "portal not found")
		}
		if _, err := s.requireOrgAdmin(ctx, portal.OrgID); err != nil {
			return "", "", err
		}
		if portal.Hostname == "" {
			return "", "", connect.Errorf(connect.CodeFailedPrecondition, "portal has no hostname")
		}
		domain, orgID = bareHost(portal.Hostname), portal.OrgID
	default:
		if err := s.requireSystemAdmin(ctx); err != nil {
			return "", "", err
		}
		return s.engine.primaryHost(ctx), "", nil
	}
	// Instance switch still gates everyone below system admin
	if !s.engine.ACMEEnabled(ctx) && !s.isSystemAdmin(ctx) {
		return "", "", connect.Errorf(connect.CodeFailedPrecondition,
			"automatic issuance is off for this instance, until it is on only a system admin orders or verifies certificates")
	}
	if orgID != "" {
		if err := s.engine.Policy().Allowed(ctx, domain, orgID); err != nil {
			return "", "", connect.NewError(connect.CodeFailedPrecondition, err.Error()).WithCause(err)
		}
	}
	return domain, orgID, nil
}

// Ca quota and outbound calls capped per org
func orgLimited(limiter *admin.Limiter, orgID, what string) error {
	if orgID == "" {
		return nil
	}
	if allowed, _, resetAt := limiter.Take("org:" + orgID); !allowed {
		return connect.Errorf(connect.CodeResourceExhausted,
			"%s rate limit reached for this organization, retry in %s", what, time.Until(resetAt).Round(time.Second))
	}
	return nil
}

func (s *Service) IssueCertificate(ctx context.Context, req *v1.IssueCertificateRequest) (*v1.IssueCertificateResponse, error) {
	domain, orgID, err := s.acmeTarget(ctx, req.GetDomainId(), req.GetPortalId())
	if err != nil {
		return nil, err
	}
	if err := orgLimited(s.orgIssue, orgID, "issuance"); err != nil {
		return nil, err
	}
	info, ordered, err := s.engine.RequestCertificate(ctx, domain, req.Force)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("issuance failed: %w", err).Error())
	}
	if ordered {
		s.log.Info("certificate issued for %s (expires %s)", domain, info.NotAfter.AsTime())
	}
	return &v1.IssueCertificateResponse{Cert: info, Ordered: ordered}, nil
}

func (s *Service) VerifyACME(ctx context.Context, req *v1.VerifyACMERequest) (*v1.VerifyACMEResponse, error) {
	domain, orgID, err := s.acmeTarget(ctx, req.GetDomainId(), req.GetPortalId())
	if err != nil {
		return nil, err
	}
	if err := orgLimited(s.orgVerify, orgID, "verification"); err != nil {
		return nil, err
	}
	return s.engine.VerifyACME(ctx, domain), nil
}
