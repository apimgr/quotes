package database

import (
	"context"
	cryptorand "crypto/rand"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	mathrand "math/rand"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	_ "github.com/tursodatabase/libsql-client-go/libsql"
	_ "modernc.org/sqlite"
)

const (
	defaultMaxOpen = 25
	defaultMaxIdle = 5
	writeTimeout   = 10 * time.Second
)

type Store struct {
	connectionMu         sync.RWMutex
	recoveryMu           sync.Mutex
	write                *sql.DB
	read                 *sql.DB
	retired              []*sql.DB
	reopen               func() (*Store, error)
	remote               bool
	generatedSecretNames []string
	tokenIDColumn        string
	rateLimitCleanupMu   sync.Mutex
	rateLimitCleanupAt   time.Time
	maintenanceMu        sync.RWMutex
	maintenance          *SchemaMaintenance
	maintenanceLogged    bool
	retryInterval        time.Duration
	maxAttempts          int
}

// SchemaMaintenance describes a migration that remains incomplete while the server stays available.
type SchemaMaintenance struct {
	Reason      string
	Message     string
	Since       time.Time
	Attempts    int
	LastAttempt time.Time
	NextAttempt time.Time
	Exhausted   bool
}

type schemaMigrationError struct {
	table, statement string
	err              error
}

func (e *schemaMigrationError) Error() string {
	return fmt.Sprintf("schema migration table=%s statement=%q: %v", e.table, e.statement, e.err)
}

func (e *schemaMigrationError) Unwrap() error { return e.err }

// SchemaMaintenance returns a safe snapshot of the current migration maintenance state.
func (s *Store) SchemaMaintenance() (SchemaMaintenance, bool) {
	if s == nil {
		return SchemaMaintenance{}, false
	}
	s.maintenanceMu.RLock()
	defer s.maintenanceMu.RUnlock()
	if s.maintenance == nil {
		return SchemaMaintenance{}, false
	}
	return *s.maintenance, true
}

func (s *Store) setSchemaMaintenance(err error) {
	s.maintenanceMu.Lock()
	interval := s.retryInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if s.maintenance == nil {
		now := time.Now().UTC()
		s.maintenance = &SchemaMaintenance{Reason: "database_migration", Message: "A database schema upgrade could not be completed. Check the server log and correct the reported data issue.", Since: now}
	}
	s.maintenance.Attempts++
	s.maintenance.LastAttempt = time.Now().UTC()
	s.maintenance.Exhausted = s.maxAttempts > 0 && s.maintenance.Attempts >= s.maxAttempts
	if !s.maintenance.Exhausted {
		s.maintenance.NextAttempt = s.maintenance.LastAttempt.Add(interval)
	} else {
		s.maintenance.NextAttempt = time.Time{}
	}
	if !s.maintenanceLogged {
		var failure *schemaMigrationError
		if errors.As(err, &failure) {
			key := failure.table + "\x00" + failure.statement
			if _, loaded := schemaMigrationErrorsLogged.LoadOrStore(key, struct{}{}); !loaded {
				log.Printf("ERROR %v", err)
			}
		} else {
			log.Printf("ERROR database schema migration failed")
		}
		s.maintenanceLogged = true
	}
	s.maintenanceMu.Unlock()
	s.persistMaintenanceState()
}

// SetSelfHealingPolicy sets the schema/database retry pacing and attempt limit.
func (s *Store) SetSelfHealingPolicy(interval time.Duration, maxAttempts int) {
	if s == nil {
		return
	}
	if interval <= 0 {
		interval = 30 * time.Second
	}
	s.maintenanceMu.Lock()
	s.retryInterval, s.maxAttempts = interval, maxAttempts
	if s.maintenance != nil {
		s.maintenance.Exhausted = maxAttempts > 0 && s.maintenance.Attempts >= maxAttempts
		if s.maintenance.Exhausted {
			s.maintenance.NextAttempt = time.Time{}
		} else {
			s.maintenance.NextAttempt = time.Now().UTC().Add(interval)
		}
	}
	s.maintenanceMu.Unlock()
}

func (s *Store) setConnectionMaintenance() {
	s.markConnectionMaintenance(true)
}

func (s *Store) markConnectionMaintenance(countAttempt bool) {
	s.maintenanceMu.Lock()
	interval := s.retryInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	now := time.Now().UTC()
	if s.maintenance == nil {
		s.maintenance = &SchemaMaintenance{Reason: "database_connection", Message: "The database is unavailable. Check the configured connection and server log.", Since: now}
	}
	if countAttempt {
		s.maintenance.Attempts++
		s.maintenance.LastAttempt = now
	}
	s.maintenance.Exhausted = s.maxAttempts > 0 && s.maintenance.Attempts >= s.maxAttempts
	if !s.maintenance.Exhausted {
		s.maintenance.NextAttempt = now.Add(interval)
	} else {
		s.maintenance.NextAttempt = time.Time{}
	}
	if !s.maintenanceLogged {
		log.Printf("ERROR database connection failed; entering maintenance mode")
		s.maintenanceLogged = true
	}
	s.maintenanceMu.Unlock()
	s.persistMaintenanceState()
}

func (s *Store) clearSchemaMaintenance() {
	s.maintenanceMu.Lock()
	wasPending := s.maintenance != nil
	s.maintenance = nil
	s.maintenanceMu.Unlock()
	if wasPending {
		s.persistMaintenanceState()
	}
}

func (s *Store) persistMaintenanceState() {
	if s == nil {
		return
	}
	info, pending := s.SchemaMaintenance()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_ = s.writeOnce(ctx, func(tx *sql.Tx) error {
		if !pending {
			_, err := tx.ExecContext(ctx, s.mapObjectNames(`DELETE FROM server_state WHERE key=?`), "maintenance_state")
			return err
		}
		encoded, err := json.Marshal(info)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO server_state(key,value,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value,updated_at=excluded.updated_at`), "maintenance_state", string(encoded), time.Now().UTC().Format(time.RFC3339Nano))
		return err
	})
}

// TokenIDColumn returns the externally safe token identifier column selected by migration.
func (s *Store) TokenIDColumn() string {
	if s.tokenIDColumn == "public_id" {
		return "public_id"
	}
	return "id"
}

type Pool struct {
	MaxOpen     int
	MaxIdle     int
	MaxLifetime time.Duration
	MaxIdleTime time.Duration
}

var schemaMigrationErrorsLogged sync.Map

var databaseObjectNames = regexp.MustCompile(`\b(rate_limits|idx_rate_limits_window|audit_log|idx_audit_timestamp|idx_audit_category|idx_audit_actor_ip|idx_audit_target|app_secrets|security_pgp_metadata|server_state|health_stats|health_request_hours|scheduler_tasks|scheduler_history|idx_scheduler_history_task|idx_scheduler_history_started|scheduler_commands|backups|idx_backups_created|owners|api_tokens|idx_api_tokens_primary|idx_api_tokens_hash|idx_api_tokens_prefix|idx_api_tokens_owner|idx_api_tokens_active|idx_api_tokens_public_id|security_reports|idx_security_reports_status|security_thanks|captcha_challenges|idx_captcha_challenges_expires|ip_blocks|idx_ip_blocks_expiry)\b`)

// DatabaseObjectName is the sole mapping for database table and index identifiers.
func (s *Store) DatabaseObjectName(name string) string {
	if s != nil && s.remote {
		return "srv_" + name
	}
	return name
}

func (s *Store) mapObjectNames(statement string) string {
	return databaseObjectNames.ReplaceAllStringFunc(statement, func(name string) string {
		return s.DatabaseObjectName(name)
	})
}

// MapObjectNames applies the SQLite or remote table and index names to a SQL statement.
func (s *Store) MapObjectNames(statement string) string {
	return s.mapObjectNames(statement)
}

func OpenSQLite(path string, pool Pool) (*Store, error) {
	return OpenSQLiteWithLegacySecrets(path, pool, nil)
}

// OpenSQLiteWithLegacySecrets imports pre-database rotation values before
// generating any missing app_secrets rows.
func OpenSQLiteWithLegacySecrets(path string, pool Pool, legacy map[string]string) (*Store, error) {
	if path == "" {
		return nil, errors.New("database path cannot be empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve database path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0750); err != nil {
		return nil, fmt.Errorf("create database directory: %w", err)
	}
	databaseFile, err := os.OpenFile(absolute, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("create SQLite database file: %w", err)
	}
	if err := databaseFile.Chmod(0600); err != nil {
		_ = databaseFile.Close()
		return nil, fmt.Errorf("secure SQLite database file: %w", err)
	}
	if err := databaseFile.Close(); err != nil {
		return nil, fmt.Errorf("close SQLite database file: %w", err)
	}
	if pool.MaxOpen <= 0 {
		pool.MaxOpen = defaultMaxOpen
	}
	if pool.MaxIdle <= 0 {
		pool.MaxIdle = defaultMaxIdle
	}
	if pool.MaxLifetime <= 0 {
		pool.MaxLifetime = 5 * time.Minute
	}
	if pool.MaxIdleTime <= 0 {
		pool.MaxIdleTime = time.Minute
	}
	base, err := sqliteDSN(absolute)
	if err != nil {
		return nil, err
	}
	write, err := sql.Open("sqlite", base+"&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("open SQLite writer: %w", err)
	}
	write.SetMaxOpenConns(1)
	write.SetMaxIdleConns(1)
	write.SetConnMaxLifetime(0)
	read, err := sql.Open("sqlite", base+"&_pragma=query_only(1)")
	if err != nil {
		_ = write.Close()
		return nil, fmt.Errorf("open SQLite readers: %w", err)
	}
	read.SetMaxOpenConns(pool.MaxOpen)
	read.SetMaxIdleConns(pool.MaxIdle)
	read.SetConnMaxLifetime(pool.MaxLifetime)
	read.SetConnMaxIdleTime(pool.MaxIdleTime)
	store := &Store{write: write, read: read}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := write.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("connect SQLite writer: %w", err)
	}
	var journal string
	if err := write.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&journal); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("check SQLite journal mode: %w", err)
	}
	if !strings.EqualFold(journal, "wal") {
		_ = store.Close()
		return nil, fmt.Errorf("SQLite journal mode for %s is %q, want WAL", absolute, journal)
	}
	if err := read.PingContext(ctx); err != nil {
		_ = store.Close()
		return nil, fmt.Errorf("connect SQLite reader: %w", err)
	}
	if err := store.EnsureSchema(ctx); err != nil {
		var migrationErr *schemaMigrationError
		if !errors.As(err, &migrationErr) {
			_ = store.Close()
			return nil, err
		}
	}
	if _, err := store.ImportLegacySecrets(ctx, legacy); err != nil {
		_ = store.Close()
		return nil, err
	}
	generated, err := store.InitializeSecretsWithReport(ctx)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	store.generatedSecretNames = generated
	return store, nil
}

// OpenConfigured opens the configured database driver. SQLite aliases resolve
// to the pure-Go SQLite driver; libSQL accepts remote libsql:// or https:// URLs.
func OpenConfigured(driver, databaseURL, token string, pool Pool) (*Store, error) {
	return OpenConfiguredWithLegacySecrets(driver, databaseURL, token, pool, nil)
}

// OpenConfiguredWithLegacySecrets preserves legacy rotation state by importing
// it before OpenConfigured creates any missing secret rows.
func OpenConfiguredWithLegacySecrets(driver, databaseURL, token string, pool Pool, legacy map[string]string) (*Store, error) {
	switch strings.ToLower(strings.TrimSpace(driver)) {
	case "sqlite", "sqlite2", "sqlite3":
		if databaseURL == "" {
			return nil, errors.New("SQLite database path is required")
		}
		if strings.HasPrefix(databaseURL, "file:") {
			parsed, err := url.Parse(databaseURL)
			if err != nil || parsed.Path == "" {
				return nil, errors.New("SQLite database URL is invalid")
			}
			databaseURL = parsed.Path
		}
		return OpenSQLiteWithLegacySecrets(databaseURL, pool, legacy)
	case "libsql", "turso":
		return openLibSQLWithLegacySecrets(databaseURL, token, pool, legacy)
	default:
		return nil, fmt.Errorf("unsupported database driver %q", driver)
	}
}

// OpenConfiguredForServer keeps startup available when a database dependency cannot be opened.
func OpenConfiguredForServer(driver, databaseURL, token string, pool Pool, legacy map[string]string) (*Store, error) {
	legacyCopy := make(map[string]string, len(legacy))
	for key, value := range legacy {
		legacyCopy[key] = value
	}
	connector := func() (*Store, error) {
		return OpenConfiguredWithLegacySecrets(driver, databaseURL, token, pool, legacyCopy)
	}
	store, err := connector()
	if err != nil {
		if strings.EqualFold(strings.TrimSpace(driver), "sqlite") || strings.EqualFold(strings.TrimSpace(driver), "sqlite2") || strings.EqualFold(strings.TrimSpace(driver), "sqlite3") {
			log.Printf("ERROR local database initialization failed: %v", err)
		} else {
			log.Printf("ERROR configured database initialization failed")
		}
		store = &Store{reopen: connector}
		store.setConnectionMaintenance()
		return store, nil
	}
	store.reopen = connector
	return store, nil
}

// Recover retries a failed database connection or incomplete schema migration in place.
func (s *Store) Recover(ctx context.Context) error {
	if s == nil {
		return errors.New("database is unavailable")
	}
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	_, pending := s.SchemaMaintenance()
	maintenance, _ := s.SchemaMaintenance()
	s.connectionMu.RLock()
	read, write := s.read, s.write
	s.connectionMu.RUnlock()
	connected := read != nil && write != nil
	if connected && !pending {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := read.PingContext(pingCtx)
		cancel()
		if err == nil {
			return nil
		}
		s.connectionMu.Lock()
		s.retired = append(s.retired, s.read)
		if s.write != s.read {
			s.retired = append(s.retired, s.write)
		}
		s.read, s.write = nil, nil
		s.connectionMu.Unlock()
		s.setConnectionMaintenance()
		connected = false
	}
	if connected && pending && maintenance.Reason == "database_migration" {
		if err := s.EnsureSchema(ctx); err != nil {
			return err
		}
		return nil
	}
	if connected && pending && maintenance.Reason == "database_connection" {
		s.connectionMu.Lock()
		s.retired = append(s.retired, s.read)
		if s.write != s.read {
			s.retired = append(s.retired, s.write)
		}
		s.read, s.write = nil, nil
		s.connectionMu.Unlock()
		connected = false
	}
	if s.reopen == nil {
		return errors.New("database reconnection is unavailable")
	}
	fresh, err := s.reopen()
	if err != nil {
		s.setConnectionMaintenance()
		return errors.New("database reconnection failed")
	}
	s.connectionMu.Lock()
	if s.read != nil {
		s.retired = append(s.retired, s.read)
	}
	if s.write != nil && s.write != s.read {
		s.retired = append(s.retired, s.write)
	}
	s.read, s.write, s.remote = fresh.read, fresh.write, fresh.remote
	s.generatedSecretNames, s.tokenIDColumn = fresh.generatedSecretNames, fresh.tokenIDColumn
	fresh.read, fresh.write = nil, nil
	s.connectionMu.Unlock()
	if info, pending := fresh.SchemaMaintenance(); pending {
		s.maintenanceMu.Lock()
		s.maintenance = &info
		s.maintenanceMu.Unlock()
		return errors.New("database schema migration remains incomplete")
	}
	s.clearSchemaMaintenance()
	return nil
}

func openLibSQLWithLegacySecrets(databaseURL, token string, pool Pool, legacy map[string]string) (*Store, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, errors.New("libSQL database URL is required")
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "libsql" && parsed.Scheme != "https" && parsed.Scheme != "http") {
		return nil, errors.New("libSQL database URL must use libsql://, https://, or http:// with a host")
	}
	if parsed.User != nil {
		return nil, errors.New("libSQL database credentials must use the token field or authToken query parameter")
	}
	if parsed.Scheme == "http" {
		private, err := privateDatabaseHost(parsed.Hostname())
		if err != nil || !private {
			return nil, errors.New("unencrypted HTTP libSQL is allowed only for a loopback or private host")
		}
	}
	if token != "" && parsed.Query().Get("authToken") == "" {
		query := parsed.Query()
		query.Set("authToken", token)
		parsed.RawQuery = query.Encode()
	}
	db, err := sql.Open("libsql", parsed.String())
	if err != nil {
		return nil, errors.New("open libSQL database failed")
	}
	if pool.MaxOpen > 0 {
		db.SetMaxOpenConns(pool.MaxOpen)
	} else {
		db.SetMaxOpenConns(defaultMaxOpen)
	}
	if pool.MaxIdle > 0 {
		db.SetMaxIdleConns(pool.MaxIdle)
	} else {
		db.SetMaxIdleConns(defaultMaxIdle)
	}
	if pool.MaxLifetime > 0 {
		db.SetConnMaxLifetime(pool.MaxLifetime)
	} else {
		db.SetConnMaxLifetime(5 * time.Minute)
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, errors.New("connect libSQL database failed")
	}
	store := &Store{write: db, read: db, remote: true}
	if err := store.EnsureSchema(ctx); err != nil {
		var migrationErr *schemaMigrationError
		if !errors.As(err, &migrationErr) {
			_ = store.Close()
			return nil, err
		}
	}
	if _, err := store.ImportLegacySecrets(ctx, legacy); err != nil {
		_ = store.Close()
		return nil, err
	}
	generated, err := store.InitializeSecretsWithReport(ctx)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	store.generatedSecretNames = generated
	return store, nil
}

func privateDatabaseHost(host string) (bool, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate(), nil
	}
	addresses, err := net.LookupIP(host)
	if err != nil {
		return false, err
	}
	if len(addresses) == 0 {
		return false, errors.New("libSQL host resolved to no addresses")
	}
	for _, address := range addresses {
		if !address.IsLoopback() && !address.IsPrivate() {
			return false, nil
		}
	}
	return true, nil
}

// IntegrityCheck validates an existing SQLite database without creating or modifying it.
func IntegrityCheck(path string) error {
	if path == "" {
		return errors.New("database path cannot be empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve database path: %w", err)
	}
	info, err := os.Lstat(absolute)
	if err != nil {
		return fmt.Errorf("inspect database file: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("database must be a regular non-symlink file")
	}
	fileURL := (&url.URL{Scheme: "file", Path: absolute}).String()
	query := url.Values{"mode": []string{"ro"}, "_pragma": []string{"query_only(1)", "busy_timeout(10000)"}}
	db, err := sql.Open("sqlite", fileURL+"?"+query.Encode())
	if err != nil {
		return fmt.Errorf("open database read-only: %w", err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("run SQLite integrity check: %w", err)
	}
	defer func() { _ = rows.Close() }()
	count := 0
	for rows.Next() {
		var result string
		if err := rows.Scan(&result); err != nil {
			return fmt.Errorf("read SQLite integrity check: %w", err)
		}
		if result != "ok" {
			return fmt.Errorf("SQLite integrity check failed: %s", result)
		}
		count++
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read SQLite integrity check: %w", err)
	}
	if count != 1 {
		return fmt.Errorf("SQLite integrity check returned %d results, want one", count)
	}
	return nil
}

func sqliteDSN(path string) (string, error) {
	fileURL := (&url.URL{Scheme: "file", Path: path}).String()
	query := url.Values{}
	query.Add("_pragma", "busy_timeout(10000)")
	query.Add("_pragma", "journal_mode(WAL)")
	query.Add("_pragma", "synchronous(NORMAL)")
	query.Add("_pragma", "foreign_keys(1)")
	return fileURL + "?" + query.Encode(), nil
}

// Read returns the store-owned read-only handle. Callers close query rows, but
// only Store.Close closes the returned database handle.
func (s *Store) Read(ctx context.Context) (*sql.DB, error) {
	if s == nil {
		return nil, errors.New("database is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.connectionMu.RLock()
	read := s.read
	s.connectionMu.RUnlock()
	if read == nil {
		return nil, errors.New("database is unavailable")
	}
	if err := read.PingContext(ctx); err != nil {
		if ctx.Err() == nil && isConnectionFailure(err) {
			s.markConnectionMaintenance(false)
			return nil, errors.New("database is unavailable")
		}
		return nil, err
	}
	return read, nil
}

// Snapshot writes a consistent standalone SQLite database, including committed WAL state.
func (s *Store) Snapshot(ctx context.Context, destination string) error {
	if s == nil || s.write == nil {
		return errors.New("database is not open")
	}
	if s.remote {
		return errors.New("SQLite snapshot is unavailable for a remote database")
	}
	if destination == "" {
		return errors.New("snapshot destination is required")
	}
	absolute, err := filepath.Abs(destination)
	if err != nil {
		return fmt.Errorf("resolve snapshot destination: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}
	if info, err := os.Lstat(filepath.Dir(absolute)); err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("snapshot parent must be a real directory")
	}
	if _, err := os.Lstat(absolute); err == nil {
		return errors.New("snapshot destination already exists")
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("check snapshot destination: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()
	s.connectionMu.RLock()
	write := s.write
	s.connectionMu.RUnlock()
	if write == nil {
		return errors.New("database is unavailable")
	}
	if _, err := write.ExecContext(ctx, "VACUUM INTO ?", absolute); err != nil {
		return fmt.Errorf("create SQLite snapshot: %w", err)
	}
	file, err := os.OpenFile(absolute, os.O_RDONLY, 0)
	if err != nil {
		return fmt.Errorf("open SQLite snapshot: %w", err)
	}
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		_ = os.Remove(absolute)
		return fmt.Errorf("secure SQLite snapshot: %w", err)
	}
	return file.Close()
}

func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.writeWithTimeout(ctx, writeTimeout, fn)
}

// WriteLong runs one bounded transaction for operations the specification
// requires to be atomic across many stored rows.
func (s *Store) WriteLong(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.writeWithTimeout(ctx, 5*time.Minute, fn)
}

func (s *Store) writeWithTimeout(ctx context.Context, timeout time.Duration, fn func(*sql.Tx) error) error {
	if s == nil {
		return errors.New("database is unavailable")
	}
	if fn == nil {
		return errors.New("write callback cannot be nil")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		err = s.writeOnce(ctx, fn)
		if !isBusy(err) {
			if ctx.Err() == nil && isConnectionFailure(err) {
				s.markConnectionMaintenance(false)
			}
			return err
		}
		wait := time.Duration(25<<attempt)*time.Millisecond + time.Duration(mathrand.Intn(25))*time.Millisecond
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func isConnectionFailure(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrConnDone) || errors.Is(err, driver.ErrBadConn) || errors.Is(err, net.ErrClosed) {
		return true
	}
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"database is closed", "database is unavailable", "connection refused", "connection reset", "connection lost", "server closed", "broken pipe", "disk i/o error", "database or disk is full", "unable to open database file", "sqlite_ioerr", "sqlite_full", "sqlite_cantopen"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// RateLimitCounter is one persisted weighted-window counter.
type RateLimitCounter struct {
	Key         string
	Count       int64
	Previous    int64
	WindowStart time.Time
}

// LoadRateLimitCounters returns the persisted counter snapshot for cache fallback.
func (s *Store) LoadRateLimitCounters(ctx context.Context) ([]RateLimitCounter, error) {
	db, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, s.mapObjectNames(`SELECT key, count, prev_count, window_start FROM rate_limits`))
	if err != nil {
		return nil, fmt.Errorf("load rate-limit counters: %w", err)
	}
	defer func() { _ = rows.Close() }()
	counters := make([]RateLimitCounter, 0)
	for rows.Next() {
		var counter RateLimitCounter
		var windowStart int64
		if err := rows.Scan(&counter.Key, &counter.Count, &counter.Previous, &windowStart); err != nil {
			return nil, fmt.Errorf("scan rate-limit counters: %w", err)
		}
		counter.WindowStart = time.Unix(windowStart, 0).UTC()
		counters = append(counters, counter)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rate-limit counters: %w", err)
	}
	return counters, nil
}

// FlushRateLimitCounters persists the in-process snapshot without moving newer rows backward.
func (s *Store) FlushRateLimitCounters(ctx context.Context, counters []RateLimitCounter, now time.Time) error {
	return s.Write(ctx, func(tx *sql.Tx) error {
		query := s.mapObjectNames(`INSERT INTO rate_limits (key, count, prev_count, window_start, updated_at) VALUES (?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET count = CASE WHEN excluded.window_start > rate_limits.window_start THEN excluded.count WHEN excluded.window_start = rate_limits.window_start THEN MAX(rate_limits.count, excluded.count) ELSE rate_limits.count END, prev_count = CASE WHEN excluded.window_start > rate_limits.window_start THEN excluded.prev_count WHEN excluded.window_start = rate_limits.window_start THEN MAX(rate_limits.prev_count, excluded.prev_count) ELSE rate_limits.prev_count END, window_start = MAX(rate_limits.window_start, excluded.window_start), updated_at = MAX(rate_limits.updated_at, excluded.updated_at)`)
		for _, counter := range counters {
			if strings.TrimSpace(counter.Key) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, query, counter.Key, counter.Count, counter.Previous, counter.WindowStart.UTC().Unix(), now.UTC().Unix()); err != nil {
				return fmt.Errorf("flush rate-limit counter: %w", err)
			}
		}
		return nil
	})
}

// RateLimitExceeded atomically counts a request against the current and previous windows.
func (s *Store) RateLimitExceeded(ctx context.Context, key string, limit int, window time.Duration, now time.Time) (bool, error) {
	if strings.TrimSpace(key) == "" || limit < 1 || window < time.Second {
		return false, errors.New("invalid rate limit parameters")
	}
	db, err := s.Read(ctx)
	if err != nil {
		return false, err
	}
	var count, previousCount, windowStart int64
	err = db.QueryRowContext(ctx, s.mapObjectNames(`SELECT count, prev_count, window_start FROM rate_limits WHERE key=?`), key).Scan(&count, &previousCount, &windowStart)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read rate limit lockout: %w", err)
	}
	windowSeconds := int64(window / time.Second)
	elapsed := now.UTC().Unix() - windowStart
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed >= windowSeconds {
		windowsPassed := elapsed / windowSeconds
		if windowsPassed > 1 {
			return false, nil
		}
		previousCount, count = count, 0
		elapsed -= windowSeconds
	}
	weighted := float64(previousCount)*(1-float64(elapsed)/float64(windowSeconds)) + float64(count)
	return weighted >= float64(limit), nil
}

// AllowRateLimit atomically counts a request against the current and previous windows.
func (s *Store) AllowRateLimit(ctx context.Context, key string, limit int, window, retention time.Duration, now time.Time) (bool, time.Duration, error) {
	if strings.TrimSpace(key) == "" || limit < 1 || window < time.Second {
		return false, 0, errors.New("invalid rate limit parameters")
	}
	windowSeconds := int64(window / time.Second)
	minimumRetention := 2 * window
	if retention < minimumRetention {
		retention = minimumRetention
	}
	if retention < time.Hour {
		retention = time.Hour
	}
	retentionSeconds := int64(retention / time.Second)
	nowSeconds := now.UTC().Unix()
	s.rateLimitCleanupMu.Lock()
	cleanup := s.rateLimitCleanupAt.IsZero() || now.Sub(s.rateLimitCleanupAt) >= time.Minute
	if cleanup {
		s.rateLimitCleanupAt = now
	}
	s.rateLimitCleanupMu.Unlock()
	allowed := false
	var retryAfter time.Duration
	err := s.Write(ctx, func(tx *sql.Tx) error {
		if cleanup {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`DELETE FROM rate_limits WHERE window_start < ?`), nowSeconds-retentionSeconds); err != nil {
				return fmt.Errorf("clean up expired rate limit counters: %w", err)
			}
		}
		var count, previousCount, windowStart int64
		err := tx.QueryRowContext(ctx, s.mapObjectNames(`SELECT count, prev_count, window_start FROM rate_limits WHERE key=?`), key).Scan(&count, &previousCount, &windowStart)
		if errors.Is(err, sql.ErrNoRows) {
			count = 1
			previousCount = 0
			windowStart = nowSeconds
		} else if err != nil {
			return fmt.Errorf("read rate limit counter: %w", err)
		} else {
			elapsed := nowSeconds - windowStart
			if elapsed < 0 {
				elapsed = 0
			}
			if elapsed >= windowSeconds {
				windowsPassed := elapsed / windowSeconds
				if windowsPassed == 1 {
					previousCount = count
				} else {
					previousCount = 0
				}
				count = 0
				windowStart += windowsPassed * windowSeconds
			}
			count++
		}

		elapsed := nowSeconds - windowStart
		if elapsed < 0 {
			elapsed = 0
		}
		remaining := windowSeconds - elapsed
		if remaining < 0 {
			remaining = 0
		}
		estimated := float64(previousCount)*(1-float64(elapsed)/float64(windowSeconds)) + float64(count)
		allowed = estimated <= float64(limit)
		if !allowed {
			waitSeconds := float64(remaining)
			if count <= int64(limit) && previousCount > 0 {
				waitSeconds = math.Min(waitSeconds, float64(previousCount+count-int64(limit))*float64(windowSeconds)/float64(previousCount))
			}
			if waitSeconds < 1 {
				waitSeconds = 1
			}
			retryAfter = time.Duration(math.Ceil(waitSeconds)) * time.Second
		}
		if _, err := tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO rate_limits(key, count, prev_count, window_start, updated_at) VALUES(?, ?, ?, ?, ?) ON CONFLICT(key) DO UPDATE SET count=excluded.count, prev_count=excluded.prev_count, window_start=excluded.window_start, updated_at=excluded.updated_at`), key, count, previousCount, windowStart, nowSeconds); err != nil {
			return fmt.Errorf("update rate limit counter: %w", err)
		}
		return nil
	})
	return allowed, retryAfter, err
}

func (s *Store) writeOnce(ctx context.Context, fn func(*sql.Tx) error) error {
	s.connectionMu.RLock()
	write := s.write
	s.connectionMu.RUnlock()
	if write == nil {
		return errors.New("database is unavailable")
	}
	tx, err := write.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) EnsureSchema(ctx context.Context) error {
	var migrationErr error
	err := s.Write(ctx, func(tx *sql.Tx) error {
		for _, statement := range schemaStatements {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(statement)); err != nil {
				return fmt.Errorf("ensure database schema: %w", err)
			}
		}
		if err := migrateSecurityReportWindow(ctx, tx, s); err != nil {
			var pending *schemaMigrationError
			if !errors.As(err, &pending) {
				return err
			}
			migrationErr = pending
		}
		schedulerColumns, err := tx.QueryContext(ctx, s.mapObjectNames(`PRAGMA table_info(scheduler_tasks)`))
		if err != nil {
			return fmt.Errorf("inspect scheduler lock schema: %w", err)
		}
		hasLockedBy, hasLockedAt := false, false
		for schedulerColumns.Next() {
			var cid, notNull, primaryKey int
			var name, dataType string
			var defaultValue sql.NullString
			if err := schedulerColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
				_ = schedulerColumns.Close()
				return fmt.Errorf("read scheduler lock schema: %w", err)
			}
			switch name {
			case "locked_by":
				hasLockedBy = true
			case "locked_at":
				hasLockedAt = true
			}
		}
		if err := schedulerColumns.Close(); err != nil {
			return err
		}
		if !hasLockedBy {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`ALTER TABLE scheduler_tasks ADD COLUMN locked_by TEXT DEFAULT NULL`)); err != nil {
				return fmt.Errorf("add scheduler lock holder: %w", err)
			}
		}
		if !hasLockedAt {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`ALTER TABLE scheduler_tasks ADD COLUMN locked_at INTEGER DEFAULT NULL`)); err != nil {
				return fmt.Errorf("add scheduler lock timestamp: %w", err)
			}
		}
		rateColumns, err := tx.QueryContext(ctx, s.mapObjectNames(`PRAGMA table_info(rate_limits)`))
		if err != nil {
			return fmt.Errorf("inspect rate limit schema: %w", err)
		}
		hasPreviousCount := false
		for rateColumns.Next() {
			var cid, notNull, primaryKey int
			var name, dataType string
			var defaultValue sql.NullString
			if err := rateColumns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
				_ = rateColumns.Close()
				return fmt.Errorf("read rate limit schema: %w", err)
			}
			if name == "prev_count" {
				hasPreviousCount = true
			}
		}
		if err := rateColumns.Close(); err != nil {
			return err
		}
		if !hasPreviousCount {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`ALTER TABLE rate_limits ADD COLUMN prev_count INTEGER NOT NULL DEFAULT 0`)); err != nil {
				return fmt.Errorf("add previous rate limit window count: %w", err)
			}
		}
		columns, err := tx.QueryContext(ctx, s.mapObjectNames(`PRAGMA table_info(api_tokens)`))
		if err != nil {
			return fmt.Errorf("inspect owner token schema: %w", err)
		}
		hasScope := false
		hasPublicID := false
		integerID := false
		for columns.Next() {
			var cid, notNull, primaryKey int
			var name, dataType string
			var defaultValue sql.NullString
			if err := columns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
				_ = columns.Close()
				return fmt.Errorf("read owner token schema: %w", err)
			}
			if name == "scope" {
				hasScope = true
			}
			if name == "public_id" {
				hasPublicID = true
			}
			if name == "id" && strings.Contains(strings.ToUpper(dataType), "INT") {
				integerID = true
			}
		}
		if err := columns.Close(); err != nil {
			return err
		}
		if !hasScope {
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`ALTER TABLE api_tokens ADD COLUMN scope TEXT NOT NULL DEFAULT 'read-write' CHECK (scope IN ('read', 'read-write', 'global'))`)); err != nil {
				return fmt.Errorf("add owner token scope: %w", err)
			}
		}
		if integerID {
			s.tokenIDColumn = "public_id"
			if !hasPublicID {
				if _, err := tx.ExecContext(ctx, s.mapObjectNames(`ALTER TABLE api_tokens ADD COLUMN public_id TEXT`)); err != nil {
					return fmt.Errorf("add public owner token identifier: %w", err)
				}
			}
			rows, err := tx.QueryContext(ctx, s.mapObjectNames(`SELECT id FROM api_tokens WHERE public_id IS NULL OR public_id=''`))
			if err != nil {
				return err
			}
			var ids []int64
			for rows.Next() {
				var id int64
				if err := rows.Scan(&id); err != nil {
					_ = rows.Close()
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Close(); err != nil {
				return err
			}
			for _, id := range ids {
				publicID, err := uuidV7()
				if err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, s.mapObjectNames(`UPDATE api_tokens SET public_id=? WHERE id=?`), publicID, id); err != nil {
					return err
				}
			}
			if _, err := tx.ExecContext(ctx, s.mapObjectNames(`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_public_id ON api_tokens(public_id)`)); err != nil {
				return fmt.Errorf("index public owner token identifiers: %w", err)
			}
		} else {
			s.tokenIDColumn = "id"
		}
		if _, err := tx.ExecContext(ctx, s.mapObjectNames(`UPDATE api_tokens SET scope='global' WHERE kind='primary' AND scope<>'global'`)); err != nil {
			return fmt.Errorf("set primary token scope: %w", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if migrationErr != nil {
		s.setSchemaMaintenance(migrationErr)
		return migrationErr
	}
	s.clearSchemaMaintenance()
	return nil
}

func migrateSecurityReportWindow(ctx context.Context, tx *sql.Tx, store *Store) error {
	columns, err := tx.QueryContext(ctx, store.mapObjectNames(`PRAGMA table_info(security_reports)`))
	if err != nil {
		return migrationFailure("security_reports", "PRAGMA table_info(security_reports)", fmt.Errorf("inspect schema: %w", err))
	}
	hasIDWindow := false
	for columns.Next() {
		var cid, notNull, primaryKey int
		var name, dataType string
		var defaultValue sql.NullString
		if err := columns.Scan(&cid, &name, &dataType, &notNull, &defaultValue, &primaryKey); err != nil {
			_ = columns.Close()
			return migrationFailure("security_reports", "PRAGMA table_info(security_reports)", fmt.Errorf("read schema: %w", err))
		}
		if name == "id_window" {
			hasIDWindow = true
		}
	}
	if err := columns.Close(); err != nil {
		return migrationFailure("security_reports", "PRAGMA table_info(security_reports)", err)
	}
	if !hasIDWindow {
		if _, err := tx.ExecContext(ctx, store.mapObjectNames(`ALTER TABLE security_reports ADD COLUMN id_window BIGINT`)); err != nil {
			return migrationFailure("security_reports", "ALTER TABLE security_reports ADD COLUMN id_window BIGINT", err)
		}
	}
	const selectMissingWindows = `SELECT tracking_id,created_at FROM security_reports WHERE id_window IS NULL`
	const backfillWindow = `UPDATE security_reports SET id_window=? WHERE tracking_id=? AND id_window IS NULL`
	rows, err := tx.QueryContext(ctx, store.mapObjectNames(selectMissingWindows))
	if err != nil {
		return migrationFailure("security_reports", selectMissingWindows, fmt.Errorf("read legacy rows: %w", err))
	}
	type legacyReport struct {
		trackingID string
		createdAt  any
	}
	var reports []legacyReport
	for rows.Next() {
		var report legacyReport
		if err := rows.Scan(&report.trackingID, &report.createdAt); err != nil {
			_ = rows.Close()
			return migrationFailure("security_reports", selectMissingWindows, err)
		}
		reports = append(reports, report)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return migrationFailure("security_reports", selectMissingWindows, err)
	}
	if err := rows.Close(); err != nil {
		return migrationFailure("security_reports", selectMissingWindows, err)
	}
	for _, report := range reports {
		createdAt, err := legacyTimestampUTC(report.createdAt)
		if err != nil {
			return migrationFailure("security_reports", backfillWindow, fmt.Errorf("report %s has no parseable UTC created_at; refusing to guess its identifier window: %w", report.trackingID, err))
		}
		window := int64(math.Floor(float64(createdAt.Unix()) / 172800))
		if _, err := tx.ExecContext(ctx, store.mapObjectNames(backfillWindow), window, report.trackingID); err != nil {
			return migrationFailure("security_reports", backfillWindow, err)
		}
	}
	return nil
}

func migrationFailure(table, statement string, err error) error {
	return &schemaMigrationError{table: table, statement: statement, err: err}
}

func legacyTimestampUTC(value any) (time.Time, error) {
	switch timestamp := value.(type) {
	case time.Time:
		return timestamp.UTC(), nil
	case int64:
		return time.Unix(timestamp, 0).UTC(), nil
	case []byte:
		return parseLegacyTimestamp(string(timestamp))
	case string:
		return parseLegacyTimestamp(timestamp)
	default:
		return time.Time{}, fmt.Errorf("unsupported timestamp type %T", value)
	}
}

func parseLegacyTimestamp(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02"} {
		if parsed, err := time.Parse(layout, value); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("unparseable timestamp %q", value)
}

// ParseLegacyTimestamp parses canonical and supported legacy database timestamps.
func ParseLegacyTimestamp(value string) (time.Time, error) {
	return parseLegacyTimestamp(value)
}

func (s *Store) InitializeSecrets(ctx context.Context) error {
	_, err := s.InitializeSecretsWithReport(ctx)
	return err
}

// InitializeSecretsWithReport initializes missing application secrets and
// returns only the names created during this call.
func (s *Store) InitializeSecretsWithReport(ctx context.Context) ([]string, error) {
	var generated []string
	err := s.Write(ctx, func(tx *sql.Tx) error {
		for _, name := range []string{"installation_secret", "cookie_signing_key", "csrf_token_secret"} {
			var value [32]byte
			if _, err := cryptorand.Read(value[:]); err != nil {
				return fmt.Errorf("generate application secret: %w", err)
			}
			encoded := base64.StdEncoding.EncodeToString(value[:])
			result, err := tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO app_secrets(name,value,updated_at) VALUES (?,?,?) ON CONFLICT(name) DO NOTHING`), name, encoded, time.Now().UTC().Format(time.RFC3339Nano))
			if err != nil {
				return fmt.Errorf("initialize application secret: %w", err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("check application secret initialization: %w", err)
			}
			if count > 0 {
				generated = append(generated, name)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(generated)
	return generated, nil
}

// GeneratedSecretNames reports names created while the store was opened.
func (s *Store) GeneratedSecretNames() []string {
	return append([]string(nil), s.generatedSecretNames...)
}

// ImportLegacySecrets adds allowlisted legacy values only when their canonical
// app_secrets rows do not already exist. Call before InitializeSecrets.
func (s *Store) ImportLegacySecrets(ctx context.Context, values map[string]string) ([]string, error) {
	allowed := map[string]bool{
		"installation_secret":                true,
		"installation_secret_previous":       true,
		"installation_secret_previous_until": true,
		"encryption_key_previous":            true,
		"encryption_key_previous_until":      true,
	}
	keys := make([]string, 0, len(values))
	for name, value := range values {
		if !allowed[name] || strings.TrimSpace(value) == "" {
			return nil, fmt.Errorf("invalid legacy application secret %q", name)
		}
		keys = append(keys, name)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	imported := make([]string, 0, len(keys))
	err := s.Write(ctx, func(tx *sql.Tx) error {
		for _, name := range keys {
			result, err := tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO app_secrets(name,value,updated_at) VALUES (?,?,?) ON CONFLICT(name) DO NOTHING`), name, values[name], time.Now().UTC().Format(time.RFC3339Nano))
			if err != nil {
				return fmt.Errorf("import legacy application secret %s: %w", name, err)
			}
			count, err := result.RowsAffected()
			if err != nil {
				return fmt.Errorf("check legacy application secret import %s: %w", name, err)
			}
			if count > 0 {
				imported = append(imported, name)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(imported)
	return imported, nil
}

func (s *Store) Secret(ctx context.Context, name string) ([]byte, error) {
	switch name {
	case "installation_secret", "cookie_signing_key", "csrf_token_secret":
	default:
		return nil, errors.New("unknown application secret")
	}
	readDB, err := s.Read(ctx)
	if err != nil {
		return nil, err
	}
	var value string
	if err := readDB.QueryRowContext(ctx, s.mapObjectNames(`SELECT value FROM app_secrets WHERE name=?`), name).Scan(&value); err != nil {
		return nil, err
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return nil, fmt.Errorf("application secret %s is invalid", name)
	}
	return decoded, nil
}

// PreviousSecret returns a grace-period application secret while its recorded
// deadline is still in the future. It is used only to verify in-flight values.
func (s *Store) PreviousSecret(ctx context.Context, name string) ([]byte, time.Time, error) {
	if name != "installation_secret" && name != "cookie_signing_key" {
		return nil, time.Time{}, errors.New("unknown previous application secret")
	}
	readDB, err := s.Read(ctx)
	if err != nil {
		return nil, time.Time{}, err
	}
	var value string
	var untilText sql.NullString
	query := s.mapObjectNames(`SELECT value, (SELECT value FROM app_secrets WHERE name=?) FROM app_secrets WHERE name=?`)
	if err := readDB.QueryRowContext(ctx, query, name+"_previous_until", name+"_previous").Scan(&value, &untilText); err != nil {
		return nil, time.Time{}, err
	}
	if !untilText.Valid {
		return nil, time.Time{}, sql.ErrNoRows
	}
	until, err := time.Parse(time.RFC3339Nano, untilText.String)
	if err != nil {
		return nil, time.Time{}, errors.New("previous application secret deadline is invalid")
	}
	if !time.Now().UTC().Before(until) {
		return nil, until, nil
	}
	decoded, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(decoded) != 32 {
		return nil, time.Time{}, errors.New("previous application secret is invalid")
	}
	return decoded, until, nil
}

// PreviousSecretValue returns a stored previous-secret representation and its
// grace deadline. Encryption-key values remain wrapped and must be decrypted
// with the current key by the caller.
func (s *Store) PreviousSecretValue(ctx context.Context, name string) (string, time.Time, error) {
	if name != "installation_secret" && name != "encryption_key" {
		return "", time.Time{}, errors.New("unknown previous application secret")
	}
	readDB, err := s.Read(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	var value string
	var untilText sql.NullString
	query := s.mapObjectNames(`SELECT value, (SELECT value FROM app_secrets WHERE name=?) FROM app_secrets WHERE name=?`)
	if err := readDB.QueryRowContext(ctx, query, name+"_previous_until", name+"_previous").Scan(&value, &untilText); err != nil {
		return "", time.Time{}, err
	}
	if !untilText.Valid {
		return "", time.Time{}, sql.ErrNoRows
	}
	until, err := time.Parse(time.RFC3339Nano, untilText.String)
	if err != nil {
		return "", time.Time{}, errors.New("previous application secret deadline is invalid")
	}
	if !time.Now().UTC().Before(until) {
		return "", until, nil
	}
	return value, until, nil
}

func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.connectionMu.Lock()
	write, read, retired := s.write, s.read, s.retired
	s.write, s.read, s.retired = nil, nil, nil
	s.connectionMu.Unlock()
	var checkpointErr error
	if write != nil && !s.remote {
		if _, err := write.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
			checkpointErr = fmt.Errorf("checkpoint SQLite database: %w", err)
		}
	}
	if read == write {
		if write == nil {
			return errors.Join(checkpointErr, closeDatabases(retired))
		}
		return errors.Join(checkpointErr, write.Close(), closeDatabases(retired))
	}
	var readErr, writeErr error
	if read != nil {
		readErr = read.Close()
	}
	if write != nil {
		writeErr = write.Close()
	}
	retiredErr := closeDatabases(retired)
	if readErr != nil {
		return errors.Join(checkpointErr, readErr, writeErr, retiredErr)
	}
	return errors.Join(checkpointErr, writeErr, retiredErr)
}

func closeDatabases(databases []*sql.DB) error {
	var result error
	for _, db := range databases {
		if db != nil {
			result = errors.Join(result, db.Close())
		}
	}
	return result
}

func isBusy(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToUpper(err.Error())
	return strings.Contains(message, "SQLITE_BUSY") || strings.Contains(message, "SQLITE_LOCKED") || strings.Contains(message, "DATABASE IS LOCKED")
}

func uuidV7() (string, error) {
	var value [16]byte
	if _, err := cryptorand.Read(value[:]); err != nil {
		return "", err
	}
	ms := uint64(time.Now().UTC().UnixMilli())
	value[0] = byte(ms >> 40)
	value[1] = byte(ms >> 32)
	value[2] = byte(ms >> 24)
	value[3] = byte(ms >> 16)
	value[4] = byte(ms >> 8)
	value[5] = byte(ms)
	value[6] = value[6]&0x0f | 0x70
	value[8] = value[8]&0x3f | 0x80
	encoded := hex.EncodeToString(value[:])
	return encoded[:8] + "-" + encoded[8:12] + "-" + encoded[12:16] + "-" + encoded[16:20] + "-" + encoded[20:], nil
}

var schemaStatements = []string{
	`CREATE TABLE IF NOT EXISTS rate_limits (key TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 1, prev_count INTEGER NOT NULL DEFAULT 0, window_start INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), updated_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')))`,
	`CREATE INDEX IF NOT EXISTS idx_rate_limits_window ON rate_limits(window_start)`,
	`CREATE TABLE IF NOT EXISTS audit_log (id INTEGER PRIMARY KEY AUTOINCREMENT, timestamp INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), level TEXT NOT NULL DEFAULT 'info', category TEXT NOT NULL, action TEXT NOT NULL, actor_ip TEXT, target_type TEXT, target_id TEXT, details TEXT, success INTEGER NOT NULL DEFAULT 1)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_timestamp ON audit_log(timestamp)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_category ON audit_log(category)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_actor_ip ON audit_log(actor_ip)`,
	`CREATE INDEX IF NOT EXISTS idx_audit_target ON audit_log(target_type, target_id)`,
	`CREATE TABLE IF NOT EXISTS app_secrets (name TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS security_pgp_metadata (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS server_state (key TEXT PRIMARY KEY, value TEXT NOT NULL, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP)`,
	`CREATE TABLE IF NOT EXISTS health_stats (id INTEGER PRIMARY KEY CHECK(id=1), requests_total INTEGER NOT NULL DEFAULT 0)`,
	`INSERT OR IGNORE INTO health_stats(id, requests_total) VALUES(1, 0)`,
	`CREATE TABLE IF NOT EXISTS health_request_hours (hour INTEGER PRIMARY KEY, request_count INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS scheduler_tasks (id TEXT PRIMARY KEY, name TEXT NOT NULL, enabled INTEGER NOT NULL DEFAULT 1, schedule TEXT NOT NULL, last_run INTEGER, next_run INTEGER, last_status TEXT, last_error TEXT, run_count INTEGER NOT NULL DEFAULT 0, fail_count INTEGER NOT NULL DEFAULT 0, locked_by TEXT DEFAULT NULL, locked_at INTEGER DEFAULT NULL)`,
	`CREATE TABLE IF NOT EXISTS scheduler_history (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER, status TEXT NOT NULL, error TEXT, duration_ms INTEGER)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_task ON scheduler_history(task_id)`,
	`CREATE INDEX IF NOT EXISTS idx_scheduler_history_started ON scheduler_history(started_at)`,
	`CREATE TABLE IF NOT EXISTS scheduler_commands (id INTEGER PRIMARY KEY AUTOINCREMENT, task_id TEXT NOT NULL, action TEXT NOT NULL CHECK(action IN ('run','enable','disable')), created_at INTEGER NOT NULL, processed_at INTEGER, error TEXT)`,
	`CREATE TABLE IF NOT EXISTS backups (id INTEGER PRIMARY KEY AUTOINCREMENT, filename TEXT NOT NULL UNIQUE, filepath TEXT NOT NULL, size_bytes INTEGER NOT NULL, type TEXT NOT NULL DEFAULT 'auto', created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), checksum TEXT, notes TEXT)`,
	`CREATE INDEX IF NOT EXISTS idx_backups_created ON backups(created_at)`,
	`CREATE TABLE IF NOT EXISTS owners (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), last_seen_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')))`,
	`CREATE TABLE IF NOT EXISTS api_tokens (id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES owners(id) ON DELETE CASCADE, kind TEXT NOT NULL CHECK (kind IN ('primary', 'linked')), name TEXT, scope TEXT NOT NULL DEFAULT 'read-write' CHECK (scope IN ('read', 'read-write', 'global')), token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL, token_last4 TEXT NOT NULL, token_enc TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT (strftime('%s', 'now')), rotated_at INTEGER, expires_at INTEGER, last_used_at INTEGER, revoked_at INTEGER, revoked_reason TEXT)`,
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_api_tokens_primary ON api_tokens(owner_id) WHERE kind = 'primary' AND revoked_at IS NULL`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_hash ON api_tokens(token_hash)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_prefix ON api_tokens(token_prefix)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_owner ON api_tokens(owner_id)`,
	`CREATE INDEX IF NOT EXISTS idx_api_tokens_active ON api_tokens(revoked_at) WHERE revoked_at IS NULL`,
	`CREATE TABLE IF NOT EXISTS security_reports (tracking_id VARCHAR(32) PRIMARY KEY, id_window BIGINT NOT NULL, severity VARCHAR(16) NOT NULL, component VARCHAR(255) NOT NULL, status VARCHAR(16) NOT NULL DEFAULT 'received', body_enc BLOB NOT NULL, body_alg VARCHAR(16) NOT NULL, contact_enc BLOB, credit_pref VARCHAR(8) NOT NULL DEFAULT 'no', credit_name VARCHAR(100), researcher_comment TEXT NOT NULL DEFAULT '', disclosure_date DATE, cve_requested BOOLEAN NOT NULL DEFAULT FALSE, token_hash VARCHAR(64) NOT NULL, token_last_used DATE, created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, closed_at TIMESTAMP)`,
	`CREATE INDEX IF NOT EXISTS idx_security_reports_status ON security_reports(status, created_at)`,
	`CREATE TABLE IF NOT EXISTS security_thanks (tracking_id VARCHAR(32) PRIMARY KEY, credit VARCHAR(120) NOT NULL, severity VARCHAR(16) NOT NULL, disclosed_on DATE NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS captcha_challenges (id VARCHAR(32) PRIMARY KEY, answer_hash VARCHAR(64) NOT NULL, expires_at TIMESTAMP NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_captcha_challenges_expires ON captcha_challenges(expires_at)`,
	`CREATE TABLE IF NOT EXISTS ip_blocks (ip VARCHAR(64) PRIMARY KEY, reason TEXT NOT NULL, blocked_at BIGINT NOT NULL, expires_at BIGINT NOT NULL, offense_count INTEGER NOT NULL DEFAULT 1, auto_blocked BOOLEAN NOT NULL DEFAULT TRUE)`,
	`CREATE INDEX IF NOT EXISTS idx_ip_blocks_expiry ON ip_blocks(expires_at)`,
}
