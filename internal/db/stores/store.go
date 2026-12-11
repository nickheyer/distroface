package stores

import (
	"context"
	"fmt"
	"time"

	"github.com/nickheyer/distroface/internal/db"
	"github.com/nickheyer/distroface/internal/db/migrations"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type DBConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// Everything needed to reach one database
type Options struct {
	// Empty detects from the dsn shape
	Driver Driver
	// File path for sqlite, connection url or keyword string otherwise
	DSN string
	DBConfig
}

type Store struct {
	db     *gorm.DB
	driver Driver
	// Runs after rows behind a resolved identity change
	identityHook func(ctx context.Context, userIDs []string)
}

// Registers the identity cache invalidator, nil ids means everyone
func (s *Store) OnIdentityChange(fn func(ctx context.Context, userIDs []string)) {
	s.identityHook = fn
}

func (s *Store) identityChanged(ctx context.Context, userIDs ...string) {
	if s.identityHook != nil {
		s.identityHook(ctx, userIDs)
	}
}

// Path only constructor kept for existing callers and tests
func NewSQLiteStore(dbPath string, config ...DBConfig) (*Store, error) {
	opts := Options{Driver: DriverSQLite, DSN: dbPath}
	if len(config) > 0 {
		opts.DBConfig = config[0]
	}
	return Open(opts)
}

// Connects and brings the schema up to date
func Open(opts Options) (*Store, error) {
	gdb, driver, err := OpenDB(opts)
	if err != nil {
		return nil, err
	}
	store := &Store{db: gdb, driver: driver}
	if err := store.Migrate(); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("failed to migrate database: %w", err)
	}
	return store, nil
}

// Connects without touching the schema, callers own migration
func OpenDB(opts Options) (*gorm.DB, Driver, error) {
	driver := opts.Driver
	if driver == "" {
		driver = DetectDriver(opts.DSN)
	}
	dial, err := newDialector(driver, opts.DSN)
	if err != nil {
		return nil, "", err
	}
	gdb, err := gorm.Open(dial, &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
		TranslateError: true,
	})
	if err != nil {
		return nil, "", fmt.Errorf("failed to open %s database: %w", driver, err)
	}

	sqlDB, err := gdb.DB()
	if err != nil {
		return nil, "", fmt.Errorf("failed to get database handle: %w", err)
	}
	if opts.MaxOpenConns > 0 {
		sqlDB.SetMaxOpenConns(opts.MaxOpenConns)
	}
	if opts.MaxIdleConns > 0 {
		sqlDB.SetMaxIdleConns(opts.MaxIdleConns)
	}
	if opts.ConnMaxLifetime > 0 {
		sqlDB.SetConnMaxLifetime(opts.ConnMaxLifetime)
	}
	return gdb, driver, nil
}

func (s *Store) DB() *gorm.DB {
	return s.db
}

func (s *Store) Close() error {
	sqlDB, err := s.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

func (s *Store) Migrate() error {
	root := s.db
	defer func() { s.db = root }()
	return root.Connection(func(conn *gorm.DB) error {
		s.db = conn.Session(&gorm.Session{NewDB: true})
		if err := s.migrateSchema(); err != nil {
			return err
		}
		return s.migrateData()
	})
}

// Sqlite copies tables to add constraints, cascades stay off
func (s *Store) migrateSchema() error {
	if !s.isSQLite() {
		return s.migrateTables()
	}
	if err := s.db.Exec("PRAGMA foreign_keys = OFF").Error; err != nil {
		return fmt.Errorf("failed to disable foreign keys for migration: %w", err)
	}
	err := s.migrateTables() // drop and copy
	if on := s.db.Exec("PRAGMA foreign_keys = ON").Error; on != nil {
		return fmt.Errorf("failed to re-enable foreign keys after migration: %w", on)
	}
	return err
}

func (s *Store) migrateTables() error {
	if s.isSQLite() {
		if err := s.migrateLegacySQLite(); err != nil {
			return err
		}
	}
	migrated, err := s.autoMigrate()
	if err != nil {
		return err
	}
	if migrated && s.isSQLite() {
		// Drop old indexes that conflict with new schema
		s.db.Exec("DROP INDEX IF EXISTS idx_users_username")
		s.db.Exec("DROP INDEX IF EXISTS idx_users_email")
		s.db.Exec("DROP INDEX IF EXISTS uni_users_username")
		s.db.Exec("DROP INDEX IF EXISTS uni_users_email")
	}
	return nil
}

// Every table automigrate owns
var schemaModels = []any{
	&db.User{},
	&db.Role{},
	&db.UserRole{},
	&db.Session{},
	&db.APIToken{},
	&db.Organization{},
	&db.OrgMember{},
	&db.Repository{},
	&db.Star{},
	&db.UserAvatar{},
	&db.ActivityEvent{},
	&db.SystemSetting{},
	&db.OutboundSSHKey{},
	&db.SettingsRow{},
	&db.RegistrationInvite{},
	&db.Webhook{},
	&db.WebhookDelivery{},
	&db.RegistryPortal{},
	&db.ArtifactRepository{},
	&db.Artifact{},
	&db.ArtifactProperty{},
	&db.CertificateDomain{},
	&db.ACMECacheEntry{},
	&db.ACMEAccount{},
	&db.TLSCertificate{},
	&db.AuditEvent{},
	&db.GitRepository{},
	&db.GitRedirect{},
	&db.GitTransfer{},
	&db.GitTopic{},
	&db.GitWatch{},
	&db.GitCollaborator{},
	&db.OrgTeam{},
	&db.OrgTeamMember{},
	&db.OrgTeamRepo{},
	&db.SSHKey{},
	&db.GPGKey{},
	&db.GitBranchProtection{},
	&db.GitTagProtection{},
	&db.GitCommitStatus{},
	&db.LFSObject{},
	&db.GitLFSLink{},
	&db.LFSLock{},
	&db.GitRelease{},
	&db.GitReleaseImage{},
	&db.GitPushMirror{},
	&db.GitImport{},
	&db.GitIssue{},
	&db.GitPullRequest{},
	&db.GitLabel{},
	&db.GitIssueLabel{},
	&db.GitMilestone{},
	&db.GitIssueAssignee{},
	&db.GitComment{},
	&db.GitReaction{},
	&db.GitIssueDependency{},
	&db.GitTrackedTime{},
	&db.GitIssueSubscription{},
	&db.GitReviewRequest{},
	&db.GitReview{},
	&db.GitReviewComment{},
	&db.GitProject{},
	&db.GitProjectColumn{},
	&db.GitProjectIssue{},
	&db.GitNotification{},
	&db.UserNotificationPrefs{},
	&db.MailMessage{},
	&db.MailInboundToken{},
	&db.PasswordReset{},
	&db.EmailVerification{},
	&db.ActionsRunner{},
	&db.ActionsRunnerToken{},
	&db.ActionsWorkflowState{},
	&db.ActionsRun{},
	&db.ActionsJob{},
	&db.ActionsJobLog{},
	&db.ActionsJobExec{},
	&db.ActionsSecret{},
	&db.ActionsVariable{},
	&db.ActionsArtifact{},
	&db.ActionsRunImage{},
	&db.ActionsCache{},
	&db.ActionsScheduleFire{},
	&db.AgentProvider{},
	&db.Agent{},
	&db.AgentIdentity{},
	&db.AgentSession{},
	&db.AgentSessionEvent{},
	&db.AgentApproval{},
}

// Pre multi backend databases only ever lived in sqlite
func (s *Store) migrateLegacySQLite() error {
	// Rename old webhook secret column keeping stored values
	if s.db.Migrator().HasTable("webhooks") &&
		s.db.Migrator().HasColumn(&db.Webhook{}, "secret_hash") &&
		!s.db.Migrator().HasColumn(&db.Webhook{}, "secret") {
		if err := s.db.Exec("ALTER TABLE webhooks RENAME COLUMN secret_hash TO secret").Error; err != nil {
			return fmt.Errorf("failed to rename webhook secret column: %w", err)
		}
	}

	// Stars become polymorphic, git stars fold into the same table
	if s.db.Migrator().HasTable("stars") && s.db.Migrator().HasColumn(&db.Star{}, "repo_id") {
		stmts := []string{
			`CREATE TABLE stars_v2 (id TEXT PRIMARY KEY, user_id TEXT NOT NULL, kind TEXT NOT NULL DEFAULT 'image', target_id TEXT NOT NULL DEFAULT '', created_at DATETIME, CONSTRAINT fk_stars_user FOREIGN KEY (user_id) REFERENCES users(id) ON DELETE CASCADE)`,
			`INSERT OR IGNORE INTO stars_v2 (id, user_id, kind, target_id, created_at) SELECT id, user_id, 'image', repo_id, created_at FROM stars`,
		}
		if s.db.Migrator().HasTable("git_stars") {
			stmts = append(stmts, `INSERT OR IGNORE INTO stars_v2 (id, user_id, kind, target_id, created_at) SELECT id, user_id, 'git', repo_id, created_at FROM git_stars`)
		}
		stmts = append(stmts, `DROP TABLE stars`, `ALTER TABLE stars_v2 RENAME TO stars`, `DROP TABLE IF EXISTS git_stars`)
		for _, stmt := range stmts {
			if err := s.db.Exec(stmt).Error; err != nil {
				return fmt.Errorf("failed to migrate stars: %w", err)
			}
		}
	} else if s.db.Migrator().HasTable("git_stars") {
		if s.db.Migrator().HasTable("stars") {
			if err := s.db.Exec(`INSERT OR IGNORE INTO stars (id, user_id, kind, target_id, created_at) SELECT id, user_id, 'git', repo_id, created_at FROM git_stars`).Error; err != nil {
				return fmt.Errorf("failed to fold git stars: %w", err)
			}
		}
		if err := s.db.Exec(`DROP TABLE git_stars`).Error; err != nil {
			return fmt.Errorf("failed to drop git stars: %w", err)
		}
	}

	// Identity index gains props_hash, drop stale three column version
	if s.db.Migrator().HasTable(&db.Artifact{}) && !s.db.Migrator().HasColumn(&db.Artifact{}, "props_hash") {
		if err := s.db.Exec("DROP INDEX IF EXISTS idx_artifact_identity").Error; err != nil {
			return fmt.Errorf("failed to drop artifact identity index: %w", err)
		}
	}

	// Artifact repos gain a namespace, identity moves from global name to composite
	if s.db.Migrator().HasTable(&db.ArtifactRepository{}) && !s.db.Migrator().HasColumn(&db.ArtifactRepository{}, "namespace") {
		if err := s.db.Exec("ALTER TABLE artifact_repositories ADD COLUMN namespace TEXT NOT NULL DEFAULT ''").Error; err != nil {
			return fmt.Errorf("failed to add artifact repo namespace column: %w", err)
		}
		s.db.Exec("DROP INDEX IF EXISTS idx_artifact_repositories_name")
		s.db.Exec("DROP INDEX IF EXISTS uni_artifact_repositories_name")
	}

	// Enum columns move from legacy strings to proto numbers
	if s.db.Migrator().HasTable("registry_portals") {
		if err := s.db.Exec(`UPDATE registry_portals SET cert_source = CASE cert_source
			WHEN 'none' THEN 1 WHEN 'config' THEN 2 WHEN 'manual' THEN 3 WHEN 'acme' THEN 4
			WHEN 'org_ca' THEN 5 WHEN 'org_cert' THEN 6 WHEN 'app_ca' THEN 7 END
			WHERE cert_source IN ('none','config','manual','acme','org_ca','org_cert','app_ca')`).Error; err != nil {
			return fmt.Errorf("failed to migrate portal cert sources: %w", err)
		}
	}
	if s.db.Migrator().HasTable("tls_certificates") {
		if err := s.db.Exec(`UPDATE tls_certificates SET scope = CASE scope
			WHEN 'app' THEN 1 WHEN 'app_ca' THEN 2 WHEN 'org' THEN 3
			WHEN 'org_ca' THEN 4 WHEN 'portal' THEN 5 END
			WHERE scope IN ('app','app_ca','org','org_ca','portal')`).Error; err != nil {
			return fmt.Errorf("failed to migrate tls certificate scopes: %w", err)
		}
	}
	if s.db.Migrator().HasTable("certificate_domains") {
		if err := s.db.Exec(`UPDATE certificate_domains SET scope = CASE scope
			WHEN 'system' THEN 1 WHEN 'org' THEN 2 END
			WHERE scope IN ('system','org')`).Error; err != nil {
			return fmt.Errorf("failed to migrate certificate domain scopes: %w", err)
		}
	}
	return nil
}

func (s *Store) migrateData() error {

	if err := s.backfillArtifactPropsHash(); err != nil {
		return fmt.Errorf("failed to backfill artifact props hash: %w", err)
	}

	if err := s.backfillArtifactRepoNamespace(); err != nil {
		return fmt.Errorf("failed to backfill artifact repo namespace: %w", err)
	}

	if err := s.migrateLegacySettings(); err != nil {
		return fmt.Errorf("failed to migrate legacy settings: %w", err)
	}

	if err := s.backfillPortalCertSource(); err != nil {
		return fmt.Errorf("failed to backfill portal cert source: %w", err)
	}

	// Org scoped casbin objects moved from org name to org id
	if s.db.Migrator().HasTable("casbin_rule") {
		if err := s.db.Exec(`UPDATE casbin_rule
			SET v3 = (SELECT o.id FROM organizations o WHERE o.name = casbin_rule.v3)
			WHERE ptype = 'p' AND v1 = 'organizations' AND v3 <> '*'
			AND EXISTS (SELECT 1 FROM organizations o WHERE o.name = casbin_rule.v3)`).Error; err != nil {
			return fmt.Errorf("failed to migrate casbin org objects: %w", err)
		}
	}

	if err := s.SeedSystemRoles(); err != nil {
		return fmt.Errorf("failed to seed system roles: %w", err)
	}

	if err := migrations.Run(s.db); err != nil {
		return fmt.Errorf("failed to run data migrations: %w", err)
	}

	return nil
}

// Pre explicit-source portals become manual when material exists, else none
func (s *Store) backfillPortalCertSource() error {
	unset := "cert_source = 0"
	if s.isSQLite() {
		// Pre enum rows may still hold the empty string
		unset = "cert_source IN ('', 0)"
	}
	if err := s.db.Exec(`UPDATE registry_portals SET cert_source = ?
		WHERE `+unset+` AND EXISTS (
			SELECT 1 FROM tls_certificates t
			WHERE t.scope = ? AND t.portal_id = registry_portals.id)`,
		int32(v1.CertSource_CERT_SOURCE_MANUAL), int32(v1.TLSScope_TLS_SCOPE_PORTAL)).Error; err != nil {
		return err
	}
	return s.db.Exec(`UPDATE registry_portals SET cert_source = ? WHERE `+unset,
		int32(v1.CertSource_CERT_SOURCE_NONE)).Error
}
