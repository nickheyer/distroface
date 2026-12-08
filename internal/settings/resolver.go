package settings

import (
	"context"
	"fmt"
	"sync"

	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// Store persists one protojson settings row per scope
type Store interface {
	GetSettingsValue(ctx context.Context, scope v1.SettingsScopeType, scopeID string) (string, bool, error)
	SetSettingsValue(ctx context.Context, scope v1.SettingsScopeType, scopeID, value string) error
	DeleteSettingsValue(ctx context.Context, scope v1.SettingsScopeType, scopeID string) error
	GetPortalOrgID(ctx context.Context, portalID string) (string, error)
	// Org id owning a git repository, empty for user namespaces
	GetGitRepoOrgID(ctx context.Context, repoID string) (string, error)
}

type scopeKey struct {
	scope v1.SettingsScopeType
	id    string
}

// Resolver merges stored tiers over defaults under file pins
type Resolver struct {
	store     Store
	overrides *v1.Settings
	locked    []string

	mu        sync.RWMutex
	rows      map[scopeKey]*v1.Settings
	effective map[scopeKey]effectiveEntry
	portalOrg map[string]string
	repoOrg   map[string]string
	subs      []func()
	checks    []Validator
	// Tells other instances about a local write
	broadcast func()
}

// Merged result of one scope, handed out as clones
type effectiveEntry struct {
	settings *v1.Settings
	prov     []*v1.FieldProvenance
	acme     ACMEStanding
}

func NewResolver(store Store, fileOverrides *v1.Settings) *Resolver {
	r := &Resolver{
		store:     store,
		overrides: fileOverrides,
		rows:      map[scopeKey]*v1.Settings{},
		effective: map[scopeKey]effectiveEntry{},
		portalOrg: map[string]string{},
		repoOrg:   map[string]string{},
	}
	if fileOverrides != nil {
		r.locked = setLeafPaths(fileOverrides)
	}
	return r
}

// LockedPaths lists fields pinned by the config file
func (r *Resolver) LockedPaths() []string {
	return r.locked
}

// Subscribe registers a callback fired after any settings write
func (r *Resolver) Subscribe(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subs = append(r.subs, fn)
}

// Registers a check run before every update is saved
func (r *Resolver) AddValidator(fn Validator) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks = append(r.checks, fn)
}

// Installs the cross instance announcer run after local writes
func (r *Resolver) SetBroadcaster(fn func()) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.broadcast = fn
}

// Applies a write made on another instance, caches drop and dependents rerun
func (r *Resolver) Refresh() {
	r.Invalidate()
	r.notify()
}

func (r *Resolver) announce() {
	r.mu.RLock()
	fn := r.broadcast
	r.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// Invalidate drops all cached rows
func (r *Resolver) Invalidate() {
	r.mu.Lock()
	r.rows = map[scopeKey]*v1.Settings{}
	r.effective = map[scopeKey]effectiveEntry{}
	r.portalOrg = map[string]string{}
	r.repoOrg = map[string]string{}
	r.mu.Unlock()
}

// Drops what is cached for one repository after a move or delete
func (r *Resolver) ForgetRepo(repoID string) {
	r.mu.Lock()
	delete(r.repoOrg, repoID)
	delete(r.rows, scopeKey{v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_REPO, repoID})
	delete(r.effective, scopeKey{v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_REPO, repoID})
	r.mu.Unlock()
}

// RepoOrgID is the cached org behind a repository, empty for user namespaces
func (r *Resolver) RepoOrgID(ctx context.Context, repoID string) (string, error) {
	return r.orgForRepo(ctx, repoID)
}

func (r *Resolver) notify() {
	r.mu.RLock()
	subs := append([]func(){}, r.subs...)
	r.mu.RUnlock()
	for _, fn := range subs {
		fn()
	}
}

// SeedSystem writes the file seed once when no system row exists
func (r *Resolver) SeedSystem(ctx context.Context, seed *v1.Settings) error {
	if seed == nil {
		return nil
	}
	_, found, err := r.store.GetSettingsValue(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM, "")
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	return r.save(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM, "", seed)
}

// Stored returns the raw row for one scope, empty when absent
func (r *Resolver) Stored(ctx context.Context, scope v1.SettingsScopeType, scopeID string) (*v1.Settings, error) {
	key := scopeKey{scope, scopeID}
	r.mu.RLock()
	cached, ok := r.rows[key]
	r.mu.RUnlock()
	if ok {
		return cached, nil
	}

	raw, found, err := r.store.GetSettingsValue(ctx, scope, scopeID)
	if err != nil {
		return nil, err
	}
	row := &v1.Settings{}
	if found {
		if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(raw), row); err != nil {
			return nil, fmt.Errorf("corrupt settings row %v/%s: %w", scope, scopeID, err)
		}
	}
	r.mu.Lock()
	r.rows[key] = row
	r.mu.Unlock()
	return row, nil
}

func (r *Resolver) orgForPortal(ctx context.Context, portalID string) (string, error) {
	r.mu.RLock()
	orgID, ok := r.portalOrg[portalID]
	r.mu.RUnlock()
	if ok {
		return orgID, nil
	}
	orgID, err := r.store.GetPortalOrgID(ctx, portalID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.portalOrg[portalID] = orgID
	r.mu.Unlock()
	return orgID, nil
}

func (r *Resolver) orgForRepo(ctx context.Context, repoID string) (string, error) {
	r.mu.RLock()
	orgID, ok := r.repoOrg[repoID]
	r.mu.RUnlock()
	if ok {
		return orgID, nil
	}
	orgID, err := r.store.GetGitRepoOrgID(ctx, repoID)
	if err != nil {
		return "", err
	}
	r.mu.Lock()
	r.repoOrg[repoID] = orgID
	r.mu.Unlock()
	return orgID, nil
}

// Repo resolves the repository tier falling back to system on lookup failure
func (r *Resolver) Repo(ctx context.Context, repoID string) *v1.Settings {
	eff, _, err := r.Effective(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_REPO, repoID)
	if err != nil {
		return r.System(ctx)
	}
	return eff
}

// One stored row and the tier it speaks for
type tierRow struct {
	row  *v1.Settings
	tier v1.SettingsTier
}

// Effective resolves the full chain for a scope with provenance, merged once per write
func (r *Resolver) Effective(ctx context.Context, scope v1.SettingsScopeType, scopeID string) (*v1.Settings, []*v1.FieldProvenance, error) {
	entry, err := r.resolved(ctx, scope, scopeID)
	if err != nil {
		return nil, nil, err
	}
	return entry.clone()
}

// Resolved account setup of one tier plus its standing
func (r *Resolver) ScopedACME(ctx context.Context, scope v1.SettingsScopeType, scopeID string) (*v1.ACMESettings, ACMEStanding, error) {
	entry, err := r.resolved(ctx, scope, scopeID)
	if err != nil {
		return nil, ACMEStanding{}, err
	}
	return proto.Clone(entry.settings.GetAcme()).(*v1.ACMESettings), entry.acme, nil
}

// Cached merge of one scope, filled on first read
func (r *Resolver) resolved(ctx context.Context, scope v1.SettingsScopeType, scopeID string) (effectiveEntry, error) {
	key := scopeKey{scope, scopeID}
	r.mu.RLock()
	cached, ok := r.effective[key]
	r.mu.RUnlock()
	if ok {
		return cached, nil
	}
	entry, err := r.mergeWith(ctx, scope, scopeID, nil)
	if err != nil {
		return effectiveEntry{}, err
	}
	r.mu.Lock()
	r.effective[key] = entry
	r.mu.Unlock()
	return entry, nil
}

// Callers may edit what they get, the cached copy stays pristine
func (e effectiveEntry) clone() (*v1.Settings, []*v1.FieldProvenance, error) {
	prov := make([]*v1.FieldProvenance, len(e.prov))
	for i, p := range e.prov {
		prov[i] = proto.Clone(p).(*v1.FieldProvenance)
	}
	return proto.Clone(e.settings).(*v1.Settings), prov, nil
}

// Merges tiers over defaults, pending rows replace stored ones
func (r *Resolver) mergeWith(ctx context.Context, scope v1.SettingsScopeType, scopeID string, pending map[scopeKey]*v1.Settings) (effectiveEntry, error) {
	none := effectiveEntry{}
	stored := func(sc v1.SettingsScopeType, id string) (*v1.Settings, error) {
		if row, ok := pending[scopeKey{sc, id}]; ok {
			return row, nil
		}
		return r.Stored(ctx, sc, id)
	}
	chain := []tierRow{}

	system, err := stored(v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM, "")
	if err != nil {
		return none, err
	}
	chain = append(chain, tierRow{system, v1.SettingsTier_SETTINGS_TIER_SYSTEM})

	switch scope {
	case v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG:
		org, err := stored(scope, scopeID)
		if err != nil {
			return none, err
		}
		chain = append(chain, tierRow{org, v1.SettingsTier_SETTINGS_TIER_ORG})
	case v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_PORTAL:
		orgID, err := r.orgForPortal(ctx, scopeID)
		if err != nil {
			return none, err
		}
		org, err := stored(v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG, orgID)
		if err != nil {
			return none, err
		}
		portal, err := stored(scope, scopeID)
		if err != nil {
			return none, err
		}
		chain = append(chain,
			tierRow{org, v1.SettingsTier_SETTINGS_TIER_ORG},
			tierRow{portal, v1.SettingsTier_SETTINGS_TIER_PORTAL})
	case v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_REPO:
		orgID, err := r.orgForRepo(ctx, scopeID)
		if err != nil {
			return none, err
		}
		if orgID != "" {
			org, err := stored(v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG, orgID)
			if err != nil {
				return none, err
			}
			chain = append(chain, tierRow{org, v1.SettingsTier_SETTINGS_TIER_ORG})
		}
		repo, err := stored(scope, scopeID)
		if err != nil {
			return none, err
		}
		chain = append(chain, tierRow{repo, v1.SettingsTier_SETTINGS_TIER_REPO})
	}

	// Instance tier resolved alone gates the tiers below
	var sys *v1.Settings
	standing := ACMEStanding{Configured: true, InstanceAWS: true}
	if scope != v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM {
		sys = proto.Clone(Defaults()).(*v1.Settings)
		overlay(sys.ProtoReflect(), system.ProtoReflect(), "", v1.SettingsTier_SETTINGS_TIER_SYSTEM, map[string]v1.SettingsTier{})
		if r.overrides != nil {
			overlay(sys.ProtoReflect(), r.overrides.ProtoReflect(), "", v1.SettingsTier_SETTINGS_TIER_FILE, map[string]v1.SettingsTier{})
		}
		var shared bool
		if shared, standing = acmeStanding(sys.GetAcme(), chain[1:]); !shared {
			chain[0].row = withoutPaths(system, scopedACMEPaths)
		}
	}

	eff := proto.Clone(Defaults()).(*v1.Settings)
	prov := map[string]v1.SettingsTier{}
	for _, t := range chain {
		overlay(eff.ProtoReflect(), t.row.ProtoReflect(), "", t.tier, prov)
	}
	sealGroups(eff, chain, prov)
	if r.overrides != nil {
		overlay(eff.ProtoReflect(), r.overrides.ProtoReflect(), "", v1.SettingsTier_SETTINGS_TIER_FILE, prov)
	}
	if sys != nil {
		clampGit(eff, sys.GetGit(), prov)
	}
	return effectiveEntry{settings: eff, prov: provenanceList(prov), acme: standing}, nil
}

// Lower tiers may tighten the instance git limits, a looser value falls back to the instance
func clampGit(eff *v1.Settings, sys *v1.GitSettings, prov map[string]v1.SettingsTier) {
	g := eff.GetGit()
	if g == nil || sys == nil {
		return
	}
	if sys.GetMaxRepoSizeMb() > 0 && (g.GetMaxRepoSizeMb() <= 0 || g.GetMaxRepoSizeMb() > sys.GetMaxRepoSizeMb()) {
		g.MaxRepoSizeMb = new(sys.GetMaxRepoSizeMb())
		prov["git.max_repo_size_mb"] = v1.SettingsTier_SETTINGS_TIER_SYSTEM
	}
	if !sys.GetLfsEnabled() && g.GetLfsEnabled() {
		g.LfsEnabled = new(false)
		prov["git.lfs_enabled"] = v1.SettingsTier_SETTINGS_TIER_SYSTEM
	}
	// RETENTION
	a, sa := g.GetActions(), sys.GetActions()
	if a == nil || sa == nil {
		return
	}
	if limit := sa.GetArtifactRetentionDays(); limit > 0 && (a.GetArtifactRetentionDays() <= 0 || a.GetArtifactRetentionDays() > limit) {
		a.ArtifactRetentionDays = new(limit)
		prov["git.actions.artifact_retention_days"] = v1.SettingsTier_SETTINGS_TIER_SYSTEM
	}
	if limit := sa.GetLogRetentionDays(); limit > 0 && (a.GetLogRetentionDays() <= 0 || a.GetLogRetentionDays() > limit) {
		a.LogRetentionDays = new(limit)
		prov["git.actions.log_retention_days"] = v1.SettingsTier_SETTINGS_TIER_SYSTEM
	}
	clampAgents(g.GetAgents(), sys.GetAgents(), prov)
}

// Lower tiers may only tighten agent limits and never switch on what the instance forbids
func clampAgents(a, sa *v1.GitAgentsSettings, prov map[string]v1.SettingsTier) {
	if a == nil || sa == nil {
		return
	}
	sys := v1.SettingsTier_SETTINGS_TIER_SYSTEM
	capInt32 := func(path string, limit int32, cur *int32) *int32 {
		if limit > 0 && (cur == nil || *cur <= 0 || *cur > limit) {
			prov[path] = sys
			return new(limit)
		}
		return cur
	}
	a.MaxTurns = capInt32("git.agents.max_turns", sa.GetMaxTurns(), a.MaxTurns)
	a.MaxSessionMinutes = capInt32("git.agents.max_session_minutes", sa.GetMaxSessionMinutes(), a.MaxSessionMinutes)
	a.MaxSessionsPerDay = capInt32("git.agents.max_sessions_per_day", sa.GetMaxSessionsPerDay(), a.MaxSessionsPerDay)
	a.MaxConcurrentSessions = capInt32("git.agents.max_concurrent_sessions", sa.GetMaxConcurrentSessions(), a.MaxConcurrentSessions)
	a.LogRetentionDays = capInt32("git.agents.log_retention_days", sa.GetLogRetentionDays(), a.LogRetentionDays)
	a.CommandTimeoutMinutes = capInt32("git.agents.command_timeout_minutes", sa.GetCommandTimeoutMinutes(), a.CommandTimeoutMinutes)
	if limit := sa.GetTokenBudgetPerSession(); limit > 0 && (a.GetTokenBudgetPerSession() <= 0 || a.GetTokenBudgetPerSession() > limit) {
		a.TokenBudgetPerSession = new(limit)
		prov["git.agents.token_budget_per_session"] = sys
	}
	forbid := func(path string, allowed bool, cur *bool) *bool {
		if !allowed && cur != nil && *cur {
			prov[path] = sys
			return new(false)
		}
		return cur
	}
	a.AllowCommands = forbid("git.agents.allow_commands", sa.GetAllowCommands(), a.AllowCommands)
	a.AllowRepoProviders = forbid("git.agents.allow_repo_providers", sa.GetAllowRepoProviders(), a.AllowRepoProviders)
	a.AllowRepoAgents = forbid("git.agents.allow_repo_agents", sa.GetAllowRepoAgents(), a.AllowRepoAgents)
	a.AllowFileAgents = forbid("git.agents.allow_file_agents", sa.GetAllowFileAgents(), a.AllowFileAgents)
}

// System is the common case shorthand
func (r *Resolver) System(ctx context.Context) *v1.Settings {
	eff, _, err := r.Effective(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_SYSTEM, "")
	if err != nil {
		return Defaults()
	}
	return eff
}

// Org resolves org tier falling back to system on lookup failure
func (r *Resolver) Org(ctx context.Context, orgID string) *v1.Settings {
	eff, _, err := r.Effective(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_ORG, orgID)
	if err != nil {
		return r.System(ctx)
	}
	return eff
}

// Portal resolves portal tier falling back to system on lookup failure
func (r *Resolver) Portal(ctx context.Context, portalID string) *v1.Settings {
	eff, _, err := r.Effective(ctx, v1.SettingsScopeType_SETTINGS_SCOPE_TYPE_PORTAL, portalID)
	if err != nil {
		return r.System(ctx)
	}
	return eff
}

// Update applies a field masked patch to one scope and persists it
func (r *Resolver) Update(ctx context.Context, scope v1.SettingsScopeType, scopeID string, patch *v1.Settings, paths []string) (*v1.Settings, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("update mask required")
	}
	for _, path := range paths {
		if _, err := descend((&v1.Settings{}).ProtoReflect().Descriptor(), path); err != nil {
			return nil, err
		}
		if !AllowedPath(scope, path) {
			return nil, fmt.Errorf("path %q not writable at this scope", path)
		}
		if pathCovered(path, r.locked) {
			return nil, fmt.Errorf("path %q is pinned by the config file", path)
		}
	}

	current, err := r.Stored(ctx, scope, scopeID)
	if err != nil {
		return nil, err
	}
	stored := proto.Clone(current).(*v1.Settings)
	if err := applyMask(stored, patch, paths); err != nil {
		return nil, err
	}
	if err := r.validate(ctx, scope, scopeID, paths, stored); err != nil {
		return nil, err
	}
	if err := r.save(ctx, scope, scopeID, stored); err != nil {
		return nil, err
	}
	r.notify()
	r.announce()
	return stored, nil
}

// Runs the checks against the merge the row would produce
func (r *Resolver) validate(ctx context.Context, scope v1.SettingsScopeType, scopeID string, paths []string, pending *v1.Settings) error {
	r.mu.RLock()
	checks := append([]Validator{}, r.checks...)
	r.mu.RUnlock()
	if len(checks) == 0 && !Touched(paths, "acme.challenge", "acme.dns") {
		return nil
	}
	merged, err := r.mergeWith(ctx, scope, scopeID, map[scopeKey]*v1.Settings{{scope, scopeID}: pending})
	if err != nil {
		return err
	}
	eff := merged.settings
	if err := acmeStandingRules(paths, eff.GetAcme(), merged.acme); err != nil {
		return err
	}
	for _, check := range checks {
		if err := check(ctx, scope, scopeID, paths, eff); err != nil {
			return err
		}
	}
	return nil
}

// DeleteScope removes a scope's row on org or portal deletion
func (r *Resolver) DeleteScope(ctx context.Context, scope v1.SettingsScopeType, scopeID string) error {
	if err := r.store.DeleteSettingsValue(ctx, scope, scopeID); err != nil {
		return err
	}
	r.Invalidate()
	r.notify()
	r.announce()
	return nil
}

func (r *Resolver) save(ctx context.Context, scope v1.SettingsScopeType, scopeID string, row *v1.Settings) error {
	raw, err := (protojson.MarshalOptions{UseProtoNames: true}).Marshal(row)
	if err != nil {
		return err
	}
	if err := r.store.SetSettingsValue(ctx, scope, scopeID, string(raw)); err != nil {
		return err
	}
	r.mu.Lock()
	r.rows[scopeKey{scope, scopeID}] = row
	// Any tier may feed lower scopes, merged results start over
	r.effective = map[scopeKey]effectiveEntry{}
	r.mu.Unlock()
	return nil
}
