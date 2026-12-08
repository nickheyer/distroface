package settings

import (
	"fmt"
	"sort"
	"strings"

	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// Output only fields no tier may write
var readOnlyPaths = []string{
	"auth.oidc.client_secret_set",
	"mail.password_set",
	"mail.incoming.password_set",
	"acme.account_key_set",
	"acme.eab_hmac_key_set",
	"acme.dns.tsig_secret_set",
	"acme.dns.api_token_set",
	"acme.dns.secret_access_key_set",
}

// Acme account, challenge and dns a lower tier may store
var scopedACMEPaths = []string{
	"acme.email", "acme.directory_url", "acme.challenge", "acme.dns", "acme.account_key",
	"acme.eab_key_id", "acme.eab_hmac_key", "acme.ca_bundle",
}

// Credentials bound to one directory, never inherited across directories
var acmeAccountPaths = []string{"acme.account_key", "acme.eab_key_id", "acme.eab_hmac_key", "acme.ca_bundle"}

// How an org or portal comes by its acme setup
type ACMEStanding struct {
	Configured  bool // Uses the instance setup or stores its own
	InstanceAWS bool // Keyless route53 may sign as the instance
}

// Instance toggles decide what the tiers below receive
func acmeStanding(sys *v1.ACMESettings, lower []tierRow) (shared bool, standing ACMEStanding) {
	owned := storesAny(lower, scopedACMEPaths)
	open := sys.GetInheritable() && sys.GetModifiable()
	shared = sys.GetInheritable() && (open || !owned)
	return shared, ACMEStanding{
		Configured:  owned || shared,
		InstanceAWS: open || !storesAny(lower, []string{"acme.dns"}),
	}
}

func storesAny(rows []tierRow, roots []string) bool {
	for _, t := range rows {
		for _, path := range setLeafPaths(t.row) {
			if within(path, roots) {
				return true
			}
		}
	}
	return false
}

// Copy of a row with the paths cleared
func withoutPaths(row *v1.Settings, paths []string) *v1.Settings {
	out := proto.Clone(row).(*v1.Settings)
	_ = applyMask(out, &v1.Settings{}, paths)
	return out
}

// Relay and sender, owned together by one tier
var mailRelayPaths = []string{
	"mail.smtp_host", "mail.smtp_port", "mail.security", "mail.username",
	"mail.password", "mail.from_address", "mail.from_name", "mail.reply_to", "mail.skip_tls_verify",
}

// Mail paths a lower tier may store, throttle, network and inbox stay system
var scopedMailPaths = concat([]string{"mail.enabled"}, mailRelayPaths)

// Agent limits a repository may tighten and an org may set
var scopedAgentsPaths = []string{
	"git.agents.allow_commands",
	"git.agents.commands_runs_on",
	"git.agents.max_turns",
	"git.agents.max_session_minutes",
	"git.agents.max_sessions_per_day",
	"git.agents.max_concurrent_sessions",
	"git.agents.token_budget_per_session",
	"git.agents.log_retention_days",
	"git.agents.allow_file_agents",
	"git.agents.command_timeout_minutes",
}

// Agent policy only an org or the instance decides
var orgAgentsPaths = []string{
	"git.agents.enabled",
	"git.agents.allow_repo_providers",
	"git.agents.allow_repo_agents",
}

// Workflow settings - repo or org scope
var scopedActionsPaths = []string{
	"git.actions.default_runs_on",
	"git.actions.run_on_mirror",
	"git.actions.artifact_retention_days",
	"git.actions.log_retention_days",
}

func concat(lists ...[]string) []string {
	var out []string
	for _, l := range lists {
		out = append(out, l...)
	}
	return out
}

// Paths each non system scope may store, prefixes cover subtrees
var scopeAllowed = map[v1.SettingsScopeType][]string{
	v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG: concat([]string{
		"artifacts.max_file_size_mb",
		"artifacts.stale_upload_cleanup_hours",
		"artifacts.private_by_default",
		"artifacts.retention",
		"portals.isolated",
		"auth.anonymous_access",
		"git.lfs_enabled",
		"git.private_by_default",
		"git.default_branch",
		"git.max_repo_size_mb",
		"git.actions.enabled",
	}, scopedACMEPaths, scopedMailPaths, scopedActionsPaths, scopedAgentsPaths, orgAgentsPaths),
	v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_PORTAL: concat([]string{
		"tls.mtls_mode",
		"auth.anonymous_access",
	}, scopedACMEPaths),
	v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_REPO: concat(scopedMailPaths, scopedActionsPaths, scopedAgentsPaths),
}

// Fields one lower tier owns by setting the anchor
type sealedGroup struct {
	anchor  string
	members []string
	strict  bool // Tiers without the anchor cannot set members
}

// Credentials stay with their own relay, directory or provider
var sealedGroups = []sealedGroup{
	{anchor: "mail.smtp_host", members: mailRelayPaths, strict: true},
	{anchor: "acme.directory_url", members: acmeAccountPaths},
	{anchor: "acme.dns.provider", members: []string{"acme.dns"}},
}

// Owner values win, unset members fall back to defaults
func sealGroups(eff *v1.Settings, chain []tierRow, prov map[string]v1.SettingsTier) {
	defaults, root := Defaults().ProtoReflect(), eff.ProtoReflect()
	for _, g := range sealedGroups {
		walkLeaves(root.Descriptor(), "", func(path string) {
			if !within(path, g.members) {
				return
			}
			val, ok := leafValue(defaults, path)
			tier := v1.SettingsTier_SETTINGS_TIER_DEFAULT
			for _, t := range chain {
				row := t.row.ProtoReflect()
				own, set := leafValue(row, path)
				lower := t.tier != v1.SettingsTier_SETTINGS_TIER_SYSTEM
				_, owner := leafValue(row, g.anchor)
				switch {
				case set && (!lower || owner || !g.strict):
					val, ok, tier = own, true, t.tier
				case lower && owner:
					val, ok = leafValue(defaults, path)
					tier = v1.SettingsTier_SETTINGS_TIER_DEFAULT
				}
			}
			fds, _ := descend(root.Descriptor(), path)
			parent, leaf := root, fds[len(fds)-1]
			for _, fd := range fds[:len(fds)-1] {
				parent = parent.Mutable(fd).Message()
			}
			if ok {
				parent.Set(leaf, val)
			} else {
				parent.Clear(leaf)
			}
			if tier == v1.SettingsTier_SETTINGS_TIER_DEFAULT {
				delete(prov, path)
			} else {
				prov[path] = tier
			}
		})
	}
}

// Populated value at a dotted path, false when unset
func leafValue(m protoreflect.Message, path string) (protoreflect.Value, bool) {
	fds, err := descend(m.Descriptor(), path)
	if err != nil {
		return protoreflect.Value{}, false
	}
	for _, fd := range fds[:len(fds)-1] {
		if !m.Has(fd) {
			return protoreflect.Value{}, false
		}
		m = m.Get(fd).Message()
	}
	leaf := fds[len(fds)-1]
	if !m.Has(leaf) {
		return protoreflect.Value{}, false
	}
	return m.Get(leaf), true
}

// Path equals a root or sits under one
func within(path string, roots []string) bool {
	for _, r := range roots {
		if path == r || strings.HasPrefix(path, r+".") {
			return true
		}
	}
	return false
}

func pathCovered(path string, allowed []string) bool {
	for _, a := range allowed {
		if path == a || strings.HasPrefix(path, a+".") || strings.HasPrefix(a, path+".") {
			return true
		}
	}
	return false
}

// AllowedPath reports whether a scope may store the field
func AllowedPath(scope v1.SettingsScopeType, path string) bool {
	if pathCovered(path, readOnlyPaths) {
		return false
	}
	if scope == v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM {
		return true
	}
	return pathCovered(path, scopeAllowed[scope])
}

// Copies populated fields of src onto dst recording the supplying tier
func overlay(dst, src protoreflect.Message, prefix string, tier v1.SettingsTier, prov map[string]v1.SettingsTier) {
	src.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		path := string(fd.Name())
		if prefix != "" {
			path = prefix + "." + path
		}
		if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() && !fd.IsList() {
			overlay(dst.Mutable(fd).Message(), val.Message(), path, tier, prov)
			return true
		}
		dst.Set(fd, val)
		prov[path] = tier
		return true
	})
}

// Visits every leaf path of the schema regardless of presence
func walkLeaves(md protoreflect.MessageDescriptor, prefix string, fn func(path string)) {
	fields := md.Fields()
	for i := range fields.Len() {
		fd := fields.Get(i)
		path := string(fd.Name())
		if prefix != "" {
			path = prefix + "." + path
		}
		if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() && !fd.IsList() {
			walkLeaves(fd.Message(), path, fn)
			continue
		}
		fn(path)
	}
}

// Populated leaf paths of one message
func setLeafPaths(m proto.Message) []string {
	var out []string
	var walk func(pm protoreflect.Message, prefix string)
	walk = func(pm protoreflect.Message, prefix string) {
		pm.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
			path := string(fd.Name())
			if prefix != "" {
				path = prefix + "." + path
			}
			if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() && !fd.IsList() {
				walk(val.Message(), path)
				return true
			}
			out = append(out, path)
			return true
		})
	}
	walk(m.ProtoReflect(), "")
	sort.Strings(out)
	return out
}

// Resolves one dotted path to its terminal field within md
func descend(md protoreflect.MessageDescriptor, path string) ([]protoreflect.FieldDescriptor, error) {
	segs := strings.Split(path, ".")
	out := make([]protoreflect.FieldDescriptor, 0, len(segs))
	for i, seg := range segs {
		fd := md.Fields().ByName(protoreflect.Name(seg))
		if fd == nil {
			return nil, fmt.Errorf("unknown settings path %q", path)
		}
		out = append(out, fd)
		if i < len(segs)-1 {
			if fd.Kind() != protoreflect.MessageKind || fd.IsMap() || fd.IsList() {
				return nil, fmt.Errorf("settings path %q descends through a leaf", path)
			}
			md = fd.Message()
		}
	}
	return out, nil
}

// Sets masked paths present in patch onto stored, clears absent ones
func applyMask(stored, patch *v1.Settings, paths []string) error {
	for _, path := range paths {
		chain, err := descend(stored.ProtoReflect().Descriptor(), path)
		if err != nil {
			return err
		}
		sm := stored.ProtoReflect()
		pm := patch.ProtoReflect()
		for _, fd := range chain[:len(chain)-1] {
			sm = sm.Mutable(fd).Message()
			pm = pm.Get(fd).Message()
		}
		leaf := chain[len(chain)-1]
		if pm.IsValid() && pm.Has(leaf) {
			sm.Set(leaf, pm.Get(leaf))
		} else {
			sm.Clear(leaf)
		}
	}
	pruneEmpty(stored.ProtoReflect())
	return nil
}

// Drops submessages left with no populated fields
func pruneEmpty(m protoreflect.Message) {
	m.Range(func(fd protoreflect.FieldDescriptor, val protoreflect.Value) bool {
		if fd.Kind() == protoreflect.MessageKind && !fd.IsMap() && !fd.IsList() {
			child := val.Message()
			pruneEmpty(child)
			empty := true
			child.Range(func(protoreflect.FieldDescriptor, protoreflect.Value) bool {
				empty = false
				return false
			})
			if empty {
				m.Clear(fd)
			}
		}
		return true
	})
}

// Redact strips secret material from a settings tree in place
func Redact(s *v1.Settings) {
	if oidc := s.GetAuth().GetOidc(); oidc != nil {
		oidc.ClientSecretSet = oidc.ClientSecret != nil && *oidc.ClientSecret != ""
		oidc.ClientSecret = nil
	}
	if acme := s.GetAcme(); acme != nil {
		acme.AccountKeySet = acme.AccountKey != nil && *acme.AccountKey != ""
		acme.AccountKey = nil
		acme.EabHmacKeySet = acme.EabHmacKey != nil && *acme.EabHmacKey != ""
		acme.EabHmacKey = nil
		if dns := acme.GetDns(); dns != nil {
			dns.TsigSecretSet = dns.TsigSecret != nil && *dns.TsigSecret != ""
			dns.TsigSecret = nil
			dns.ApiTokenSet = dns.ApiToken != nil && *dns.ApiToken != ""
			dns.ApiToken = nil
			dns.SecretAccessKeySet = dns.SecretAccessKey != nil && *dns.SecretAccessKey != ""
			dns.SecretAccessKey = nil
		}
	}
	if mail := s.GetMail(); mail != nil {
		mail.PasswordSet = mail.Password != nil && *mail.Password != ""
		mail.Password = nil
		if in := mail.GetIncoming(); in != nil {
			in.PasswordSet = in.Password != nil && *in.Password != ""
			in.Password = nil
		}
	}
}

// Provenance lists the supplying tier for every leaf of the schema
func provenanceList(prov map[string]v1.SettingsTier) []*v1.FieldProvenance {
	var out []*v1.FieldProvenance
	walkLeaves((&v1.Settings{}).ProtoReflect().Descriptor(), "", func(path string) {
		tier, ok := prov[path]
		if !ok {
			tier = v1.SettingsTier_SETTINGS_TIER_DEFAULT
		}
		out = append(out, &v1.FieldProvenance{Path: path, Tier: tier})
	})
	return out
}
