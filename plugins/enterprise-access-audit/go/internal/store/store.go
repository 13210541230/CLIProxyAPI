package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/auditlog"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/model"
	_ "modernc.org/sqlite"
)

var ErrClosed = errors.New("enterprise access audit store is closed")

// Settings contains global audit control and persisted retention/text-size controls.
type Settings struct {
	Limit               model.Limit
	AuditEnabled        bool
	RetentionDays       int
	DefaultAuditEnabled bool
	MaxTextBytes        int
}

// SettingsPatch updates only non-nil settings fields.
type SettingsPatch struct {
	Limit               *model.Limit
	AuditEnabled        *bool
	RetentionDays       *int
	DefaultAuditEnabled *bool
	MaxTextBytes        *int
}

// AuditRecord is the bounded text-only record schema reserved for T2/T3.
type AuditRecord struct {
	PrimaryPoolID         *string
	Stages                map[string]int64 `json:"stages,omitempty"`
	Limit                 *model.LimitAudit
	ID                    int64
	KeyHash               string
	CreatedAt             time.Time
	Model                 string
	SourceFormat          string
	RequestID             string
	Outcome               string
	StatusCode            int
	ErrorCode             string
	ErrorType             string
	RetryAt               string
	RetryAfterSeconds     int64
	UpstreamAccounts      []string
	ErrorSummary          string
	Text                  string
	TextAvailable         bool
	TextFromHistory       bool
	TextUnavailableReason string
	TextTruncated         bool
	SecuritySignal        string
	SecurityMessage       string
}

// AuditFilter contains normalized bounded filters for management queries.
type AuditFilter struct {
	Trend          *auditlog.TrendWindow
	From           *time.Time
	To             *time.Time
	KeyHash        string
	KeyHashes      []string
	Model          string
	SourceFormat   string
	Outcome        string
	SecuritySignal string
}

// AuditPage is a deterministic bounded page of audit records.
type AuditPage struct {
	Trend    *auditlog.Trend
	Recent   map[int]auditlog.WindowCount
	Records  []AuditRecord
	Page     int
	PageSize int
	Total    int
	HasNext  bool
}

// Store owns one SQLite handle and serializes operations on that handle.
type Store struct {
	mu     sync.Mutex
	db     *sql.DB
	audit  *auditlog.Log
	closed bool
}

// Open creates or migrates the plugin database deterministically.
func Open(ctx context.Context, cfg config.Config) (*Store, error) {
	databaseExists := false
	if _, errStat := os.Stat(cfg.DatabasePath); errStat == nil {
		databaseExists = true
	} else if !errors.Is(errStat, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect plugin database: %w", errStat)
	}
	db, errOpen := sql.Open("sqlite", "file:"+cfg.DatabasePath+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if errOpen != nil {
		return nil, fmt.Errorf("open sqlite database: %w", errOpen)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	store := &Store{db: db}
	if errMigrate := store.migrate(ctx); errMigrate != nil {
		_ = db.Close()
		return nil, errMigrate
	}
	if errRetire := store.retireLegacyAudit(ctx, cfg.DatabasePath, databaseExists); errRetire != nil {
		_ = db.Close()
		return nil, errRetire
	}
	audit, errAudit := auditlog.Open(ctx, cfg.DataDir)
	if errAudit != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open JSONL audit log: %w", errAudit)
	}
	store.audit = audit
	if errSettings := store.initializeSettings(ctx, SettingsFromConfig(cfg)); errSettings != nil {
		_ = audit.Close()
		_ = db.Close()
		return nil, errSettings
	}
	return store, nil
}

// SettingsFromConfig converts validated runtime config to persisted defaults.
func SettingsFromConfig(cfg config.Config) Settings {
	return Settings{AuditEnabled: cfg.AuditEnabled, RetentionDays: cfg.RetentionDays, DefaultAuditEnabled: cfg.DefaultAuditEnabled, MaxTextBytes: cfg.MaxTextBytes}
}

func (s *Store) migrate(ctx context.Context) error {
	if _, errExec := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at INTEGER NOT NULL)`); errExec != nil {
		return fmt.Errorf("create schema migrations table: %w", errExec)
	}
	migrations := []string{
		`CREATE TABLE IF NOT EXISTS policies (
			key_hash TEXT PRIMARY KEY NOT NULL,
			denied_models TEXT NOT NULL DEFAULT '[]',
			audit_enabled INTEGER NOT NULL DEFAULT 1 CHECK (audit_enabled IN (0, 1)),
			updated_at INTEGER NOT NULL
		);
		CREATE TABLE IF NOT EXISTS settings (
			name TEXT PRIMARY KEY NOT NULL,
			value TEXT NOT NULL
		);
		CREATE TABLE IF NOT EXISTS audit_records (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			key_hash TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			model TEXT NOT NULL,
			source_format TEXT NOT NULL,
			request_id TEXT NOT NULL,
			outcome TEXT NOT NULL,
			status_code INTEGER NOT NULL DEFAULT 0,
			text TEXT NOT NULL DEFAULT '',
			text_available INTEGER NOT NULL DEFAULT 1 CHECK (text_available IN (0, 1)),
			text_unavailable_reason TEXT NOT NULL DEFAULT ''
		);`,
		`CREATE INDEX IF NOT EXISTS idx_audit_records_created_at ON audit_records(created_at DESC, id DESC);
		 CREATE INDEX IF NOT EXISTS idx_audit_records_key_hash ON audit_records(key_hash);
		 CREATE INDEX IF NOT EXISTS idx_audit_records_model ON audit_records(model);`,
		`ALTER TABLE audit_records ADD COLUMN text_truncated INTEGER NOT NULL DEFAULT 0 CHECK (text_truncated IN (0, 1));`,
		`ALTER TABLE audit_records ADD COLUMN security_signal TEXT NOT NULL DEFAULT '';
			 CREATE INDEX IF NOT EXISTS idx_audit_records_security_signal ON audit_records(security_signal);`,
		`ALTER TABLE audit_records ADD COLUMN security_message TEXT NOT NULL DEFAULT '';`,
		`CREATE TABLE IF NOT EXISTS basispoints_auth_settings (
			auth_index TEXT PRIMARY KEY NOT NULL,
			updated_at INTEGER NOT NULL
		);`,
		`ALTER TABLE policies ADD COLUMN client_limit TEXT NOT NULL DEFAULT '';`,
	}
	for version, migration := range migrations {
		var applied int
		if errScan := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM schema_migrations WHERE version = ?`, version+1).Scan(&applied); errScan != nil {
			return fmt.Errorf("check schema migration %d: %w", version+1, errScan)
		}
		if applied != 0 {
			continue
		}
		tx, errBegin := s.db.BeginTx(ctx, nil)
		if errBegin != nil {
			return fmt.Errorf("begin schema migration %d: %w", version+1, errBegin)
		}
		if _, errExec := tx.ExecContext(ctx, migration); errExec != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply schema migration %d: %w", version+1, errExec)
		}
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO schema_migrations(version, applied_at) VALUES (?, ?)`, version+1, time.Now().Unix()); errExec != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record schema migration %d: %w", version+1, errExec)
		}
		if errCommit := tx.Commit(); errCommit != nil {
			return fmt.Errorf("commit schema migration %d: %w", version+1, errCommit)
		}
	}
	return nil
}

func (s *Store) SetBasisPointsEnabled(ctx context.Context, authIndex string, enabled bool) error {
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return errors.New("auth index is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if !enabled {
		if _, errExec := s.db.ExecContext(ctx, `DELETE FROM basispoints_auth_settings WHERE auth_index = ?`, authIndex); errExec != nil {
			return fmt.Errorf("disable Basis Points for auth index %s: %w", authIndex, errExec)
		}
		return nil
	}
	if _, errExec := s.db.ExecContext(ctx, `INSERT INTO basispoints_auth_settings(auth_index, updated_at) VALUES (?, ?) ON CONFLICT(auth_index) DO UPDATE SET updated_at = excluded.updated_at`, authIndex, time.Now().Unix()); errExec != nil {
		return fmt.Errorf("enable Basis Points for auth index %s: %w", authIndex, errExec)
	}
	return nil
}

func (s *Store) IsBasisPointsEnabled(ctx context.Context, authIndex string) (bool, error) {
	authIndex = strings.TrimSpace(authIndex)
	if authIndex == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false, ErrClosed
	}
	var count int
	if errQuery := s.db.QueryRowContext(ctx, `SELECT COUNT(1) FROM basispoints_auth_settings WHERE auth_index = ?`, authIndex).Scan(&count); errQuery != nil {
		return false, fmt.Errorf("read Basis Points setting for auth index %s: %w", authIndex, errQuery)
	}
	return count != 0, nil
}

func (s *Store) ListBasisPointsEnabled(ctx context.Context) (map[string]bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	rows, errQuery := s.db.QueryContext(ctx, `SELECT auth_index FROM basispoints_auth_settings ORDER BY auth_index`)
	if errQuery != nil {
		return nil, fmt.Errorf("list Basis Points account settings: %w", errQuery)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[string]bool)
	for rows.Next() {
		var authIndex string
		if errScan := rows.Scan(&authIndex); errScan != nil {
			return nil, fmt.Errorf("scan Basis Points account setting: %w", errScan)
		}
		result[authIndex] = true
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate Basis Points account settings: %w", errRows)
	}
	return result, nil
}

func (s *Store) initializeSettings(ctx context.Context, defaults Settings) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	_, errExec := s.db.ExecContext(ctx, `INSERT OR IGNORE INTO settings(name, value) VALUES
		('audit_enabled', ?), ('retention_days', ?), ('default_audit_enabled', ?), ('max_text_bytes', ?)`, boolInt(defaults.AuditEnabled), defaults.RetentionDays, boolInt(defaults.DefaultAuditEnabled), defaults.MaxTextBytes)
	if errExec != nil {
		return fmt.Errorf("initialize plugin settings: %w", errExec)
	}
	return nil
}

// Close releases the SQLite handle and makes subsequent operations fail safely.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	if s.audit != nil {
		if errClose := s.audit.Close(); errClose != nil {
			return fmt.Errorf("close JSONL audit log: %w", errClose)
		}
	}
	if s.db == nil {
		return nil
	}
	if errClose := s.db.Close(); errClose != nil {
		return fmt.Errorf("close sqlite database: %w", errClose)
	}
	return nil
}

// GetPolicy returns a stored policy or the T1 default policy for an absent key.
func (s *Store) GetPolicy(ctx context.Context, keyHash string) (model.Policy, error) {
	return s.GetPolicyWithDefault(ctx, keyHash, true)
}

// GetPolicyWithDefault applies the persisted default-audit setting only when the key has no row.
func (s *Store) GetPolicyWithDefault(ctx context.Context, keyHash string, defaultAuditEnabled bool) (model.Policy, error) {
	keyHash, errHash := model.NormalizeKeyHash(keyHash)
	if errHash != nil {
		return model.Policy{}, errHash
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return model.Policy{}, ErrClosed
	}
	var rawModels string
	var auditEnabled int
	var updatedAt int64
	var limit model.Limit
	errQuery := s.db.QueryRowContext(ctx, `SELECT denied_models, audit_enabled, updated_at, client_limit FROM policies WHERE key_hash = ?`, keyHash).Scan(&rawModels, &auditEnabled, &updatedAt, &limit)
	if errors.Is(errQuery, sql.ErrNoRows) {
		policy := model.DefaultPolicy(keyHash)
		policy.AuditEnabled = defaultAuditEnabled
		return policy, nil
	}
	if errQuery != nil {
		return model.Policy{}, fmt.Errorf("read policy for %s: %w", keyHash, errQuery)
	}
	var denied []string
	if errUnmarshal := json.Unmarshal([]byte(rawModels), &denied); errUnmarshal != nil {
		return model.Policy{}, fmt.Errorf("decode policy for %s: %w", keyHash, errUnmarshal)
	}
	denied, errNormalize := model.NormalizeModelIDs(denied)
	if errNormalize != nil {
		return model.Policy{}, fmt.Errorf("normalize policy for %s: %w", keyHash, errNormalize)
	}
	return model.Policy{KeyHash: keyHash, DeniedModels: denied, AuditEnabled: auditEnabled != 0, UpdatedAt: updatedAt, Limit: limit}, nil
}

// ReplacePolicies applies all patches in one transaction and preserves omitted fields.
func (s *Store) ReplacePolicies(ctx context.Context, patches []model.PolicyPatch) error {
	if len(patches) == 0 {
		return nil
	}
	normalized := make([]model.PolicyPatch, len(patches))
	seen := make(map[string]struct{}, len(patches))
	for index, patch := range patches {
		keyHash, errHash := model.NormalizeKeyHash(patch.KeyHash)
		if errHash != nil {
			return fmt.Errorf("validate policy patch %d: %w", index, errHash)
		}
		if _, exists := seen[keyHash]; exists {
			return fmt.Errorf("duplicate policy key hash %q", keyHash)
		}
		seen[keyHash] = struct{}{}
		normalized[index] = patch
		normalized[index].KeyHash = keyHash
		if patch.DeniedModels != nil {
			models, errModels := model.NormalizeModelIDs(*patch.DeniedModels)
			if errModels != nil {
				return fmt.Errorf("validate denied models for %s: %w", keyHash, errModels)
			}
			normalized[index].DeniedModels = &models
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	tx, errBegin := s.db.BeginTx(ctx, nil)
	if errBegin != nil {
		return fmt.Errorf("begin policy replacement: %w", errBegin)
	}
	rollback := func(err error) error {
		_ = tx.Rollback()
		return err
	}
	defaultAuditEnabled, errDefault := getDefaultAuditEnabledTx(ctx, tx)
	if errDefault != nil {
		return rollback(errDefault)
	}
	for _, patch := range normalized {
		current, errCurrent := getPolicyTx(ctx, tx, patch.KeyHash, defaultAuditEnabled)
		if errCurrent != nil {
			return rollback(errCurrent)
		}
		if patch.DeniedModels != nil {
			current.DeniedModels = append([]string(nil), (*patch.DeniedModels)...)
		}
		if patch.AuditEnabled != nil {
			current.AuditEnabled = *patch.AuditEnabled
		}
		if patch.Limit != nil {
			current.Limit = *patch.Limit
		}
		rawModels, errMarshal := json.Marshal(current.DeniedModels)
		if errMarshal != nil {
			return rollback(fmt.Errorf("encode policy for %s: %w", patch.KeyHash, errMarshal))
		}
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO policies(key_hash, denied_models, audit_enabled, updated_at, client_limit) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(key_hash) DO UPDATE SET denied_models=excluded.denied_models, audit_enabled=excluded.audit_enabled, updated_at=excluded.updated_at, client_limit=excluded.client_limit`, patch.KeyHash, string(rawModels), boolInt(current.AuditEnabled), time.Now().Unix(), current.Limit); errExec != nil {
			return rollback(fmt.Errorf("write policy for %s: %w", patch.KeyHash, errExec))
		}
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return fmt.Errorf("commit policy replacement: %w", errCommit)
	}
	return nil
}

func getDefaultAuditEnabledTx(ctx context.Context, tx *sql.Tx) (bool, error) {
	var value string
	errQuery := tx.QueryRowContext(ctx, `SELECT value FROM settings WHERE name = 'default_audit_enabled'`).Scan(&value)
	if errors.Is(errQuery, sql.ErrNoRows) {
		return true, nil
	}
	if errQuery != nil {
		return false, fmt.Errorf("read default audit setting in policy transaction: %w", errQuery)
	}
	return value == "1", nil
}

func getPolicyTx(ctx context.Context, tx *sql.Tx, keyHash string, defaultAuditEnabled bool) (model.Policy, error) {
	var rawModels string
	var auditEnabled int
	var updatedAt int64
	var limit model.Limit
	errQuery := tx.QueryRowContext(ctx, `SELECT denied_models, audit_enabled, updated_at, client_limit FROM policies WHERE key_hash = ?`, keyHash).Scan(&rawModels, &auditEnabled, &updatedAt, &limit)
	if errors.Is(errQuery, sql.ErrNoRows) {
		policy := model.DefaultPolicy(keyHash)
		policy.AuditEnabled = defaultAuditEnabled
		return policy, nil
	}
	if errQuery != nil {
		return model.Policy{}, fmt.Errorf("read policy for %s in transaction: %w", keyHash, errQuery)
	}
	var denied []string
	if errUnmarshal := json.Unmarshal([]byte(rawModels), &denied); errUnmarshal != nil {
		return model.Policy{}, fmt.Errorf("decode policy for %s in transaction: %w", keyHash, errUnmarshal)
	}
	denied, errNormalize := model.NormalizeModelIDs(denied)
	if errNormalize != nil {
		return model.Policy{}, fmt.Errorf("normalize policy for %s in transaction: %w", keyHash, errNormalize)
	}
	return model.Policy{KeyHash: keyHash, DeniedModels: denied, AuditEnabled: auditEnabled != 0, UpdatedAt: updatedAt, Limit: limit}, nil
}

// ListPolicies returns deterministic policies for the requested hashes.
func (s *Store) ListPolicies(ctx context.Context, hashes []string) ([]model.Policy, error) {
	return s.ListPoliciesWithDefault(ctx, hashes, true)
}

// ListPoliciesWithDefault applies the supplied audit default to absent rows.
func (s *Store) ListPoliciesWithDefault(ctx context.Context, hashes []string, defaultAuditEnabled bool) ([]model.Policy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrClosed
	}
	if len(hashes) == 0 {
		rows, errQuery := s.db.QueryContext(ctx, `SELECT key_hash, denied_models, audit_enabled, updated_at, client_limit FROM policies ORDER BY key_hash`)
		if errQuery != nil {
			return nil, fmt.Errorf("list policies: %w", errQuery)
		}
		defer rows.Close()
		return scanPolicies(rows)
	}
	result := make([]model.Policy, 0, len(hashes))
	for _, rawHash := range hashes {
		keyHash, errHash := model.NormalizeKeyHash(rawHash)
		if errHash != nil {
			return nil, errHash
		}
		var rawModels string
		var auditEnabled int
		var updatedAt int64
		var limit model.Limit
		errQuery := s.db.QueryRowContext(ctx, `SELECT denied_models, audit_enabled, updated_at, client_limit FROM policies WHERE key_hash = ?`, keyHash).Scan(&rawModels, &auditEnabled, &updatedAt, &limit)
		if errors.Is(errQuery, sql.ErrNoRows) {
			policy := model.DefaultPolicy(keyHash)
			policy.AuditEnabled = defaultAuditEnabled
			result = append(result, policy)
			continue
		}
		if errQuery != nil {
			return nil, fmt.Errorf("read policy for %s: %w", keyHash, errQuery)
		}
		var denied []string
		if errUnmarshal := json.Unmarshal([]byte(rawModels), &denied); errUnmarshal != nil {
			return nil, fmt.Errorf("decode policy for %s: %w", keyHash, errUnmarshal)
		}
		denied, errNormalize := model.NormalizeModelIDs(denied)
		if errNormalize != nil {
			return nil, errNormalize
		}
		result = append(result, model.Policy{KeyHash: keyHash, DeniedModels: denied, AuditEnabled: auditEnabled != 0, UpdatedAt: updatedAt, Limit: limit})
	}
	return result, nil
}

func scanPolicies(rows *sql.Rows) ([]model.Policy, error) {
	result := make([]model.Policy, 0)
	for rows.Next() {
		var policy model.Policy
		var rawModels string
		var auditEnabled int
		if errScan := rows.Scan(&policy.KeyHash, &rawModels, &auditEnabled, &policy.UpdatedAt, &policy.Limit); errScan != nil {
			return nil, fmt.Errorf("scan policy: %w", errScan)
		}
		if errUnmarshal := json.Unmarshal([]byte(rawModels), &policy.DeniedModels); errUnmarshal != nil {
			return nil, fmt.Errorf("decode policy: %w", errUnmarshal)
		}
		var errNormalize error
		policy.DeniedModels, errNormalize = model.NormalizeModelIDs(policy.DeniedModels)
		if errNormalize != nil {
			return nil, errNormalize
		}
		policy.AuditEnabled = auditEnabled != 0
		result = append(result, policy)
	}
	if errRows := rows.Err(); errRows != nil {
		return nil, fmt.Errorf("iterate policies: %w", errRows)
	}
	return result, nil
}

// GetSettings reads persisted settings, falling back to the supplied defaults when absent.
func (s *Store) GetSettings(ctx context.Context, fallback Settings) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Settings{}, ErrClosed
	}
	return s.getSettingsLocked(ctx, fallback)
}

func (s *Store) getSettingsLocked(ctx context.Context, fallback Settings) (Settings, error) {
	result := fallback
	rows, errQuery := s.db.QueryContext(ctx, `SELECT name, value FROM settings`)
	if errQuery != nil {
		return Settings{}, fmt.Errorf("read settings: %w", errQuery)
	}
	defer rows.Close()
	for rows.Next() {
		var name, value string
		if errScan := rows.Scan(&name, &value); errScan != nil {
			return Settings{}, fmt.Errorf("scan setting: %w", errScan)
		}
		switch name {
		case "client_limit":
			if err := result.Limit.Scan(value); err != nil {
				return Settings{}, err
			}
		case "audit_enabled":
			result.AuditEnabled = value == "1"
		case "retention_days":
			if _, errScan := fmt.Sscanf(value, "%d", &result.RetentionDays); errScan != nil {
				return Settings{}, fmt.Errorf("parse retention_days: %w", errScan)
			}
		case "default_audit_enabled":
			result.DefaultAuditEnabled = value == "1"
		case "max_text_bytes":
			if _, errScan := fmt.Sscanf(value, "%d", &result.MaxTextBytes); errScan != nil {
				return Settings{}, fmt.Errorf("parse max_text_bytes: %w", errScan)
			}
		}
	}
	if errRows := rows.Err(); errRows != nil {
		return Settings{}, fmt.Errorf("iterate settings: %w", errRows)
	}
	return result, nil
}

// UpdateSettings atomically updates settings and validates every provided value first.
func (s *Store) UpdateSettings(ctx context.Context, patch SettingsPatch) error {
	if patch.RetentionDays != nil && (*patch.RetentionDays < config.MinRetentionDays || *patch.RetentionDays > config.MaxRetentionDays) {
		return fmt.Errorf("retention_days must be between %d and %d", config.MinRetentionDays, config.MaxRetentionDays)
	}
	if patch.MaxTextBytes != nil && (*patch.MaxTextBytes < config.MinMaxTextBytes || *patch.MaxTextBytes > config.MaxMaxTextBytes) {
		return fmt.Errorf("max_text_bytes must be between %d and %d", config.MinMaxTextBytes, config.MaxMaxTextBytes)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	tx, errBegin := s.db.BeginTx(ctx, nil)
	if errBegin != nil {
		return fmt.Errorf("begin settings update: %w", errBegin)
	}
	rollback := func(err error) error {
		_ = tx.Rollback()
		return err
	}
	if patch.Limit != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO settings(name,value) VALUES ('client_limit',?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, *patch.Limit); err != nil {
			return rollback(err)
		}
	}
	if patch.AuditEnabled != nil {
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO settings(name, value) VALUES ('audit_enabled', ?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, boolInt(*patch.AuditEnabled)); errExec != nil {
			return rollback(fmt.Errorf("update audit_enabled: %w", errExec))
		}
	}
	if patch.RetentionDays != nil {
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO settings(name, value) VALUES ('retention_days', ?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, *patch.RetentionDays); errExec != nil {
			return rollback(fmt.Errorf("update retention_days: %w", errExec))
		}
	}
	if patch.DefaultAuditEnabled != nil {
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO settings(name, value) VALUES ('default_audit_enabled', ?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, boolInt(*patch.DefaultAuditEnabled)); errExec != nil {
			return rollback(fmt.Errorf("update default_audit_enabled: %w", errExec))
		}
	}
	if patch.MaxTextBytes != nil {
		if _, errExec := tx.ExecContext(ctx, `INSERT INTO settings(name, value) VALUES ('max_text_bytes', ?) ON CONFLICT(name) DO UPDATE SET value=excluded.value`, *patch.MaxTextBytes); errExec != nil {
			return rollback(fmt.Errorf("update max_text_bytes: %w", errExec))
		}
	}
	if errCommit := tx.Commit(); errCommit != nil {
		return fmt.Errorf("commit settings update: %w", errCommit)
	}
	return nil
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
