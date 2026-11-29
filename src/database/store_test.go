package database

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestOpenSQLiteImportsLegacySecretsBeforeGeneratingDefaults(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "db", "server.db")
	currentSecret := base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	legacy := map[string]string{
		"installation_secret":                currentSecret,
		"installation_secret_previous":       "b2xkLWluc3RhbGxhdGlvbg==",
		"installation_secret_previous_until": "2026-12-01T00:00:00Z",
		"encryption_key_previous":            "wrapped-old-key",
		"encryption_key_previous_until":      "2026-12-20T00:00:00Z",
	}
	store, err := OpenSQLiteWithLegacySecrets(databasePath, Pool{}, legacy)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	got, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	if base64.StdEncoding.EncodeToString(got) != currentSecret {
		t.Fatal("legacy installation secret was replaced by a generated value")
	}
	readDB, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range legacy {
		var got string
		if err := readDB.QueryRow(`SELECT value FROM app_secrets WHERE name=?`, name).Scan(&got); err != nil {
			t.Errorf("app_secrets[%s] missing: %v", name, err)
			continue
		}
		if got != want {
			t.Errorf("app_secrets[%s] = %q, want %q", name, got, want)
		}
	}
}

func TestOpenSQLiteCreatesSchemaAndStableSecrets(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "db", "server.db")
	store, err := OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	first, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	readDB, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ownerTable string
	if err := readDB.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='owners'`).Scan(&ownerTable); err != nil {
		t.Fatalf("owner token schema missing: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(databasePath)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Fatalf("database mode = %04o, want 0600", info.Mode().Perm())
		}
	}
	store, err = OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	second, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	if !equalBytes(first, second) {
		t.Fatal("application secret changed after reopening the database")
	}
}

func TestOpenSQLiteAddsTokenScopesToExistingSchema(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "server.db")
	legacy, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE rate_limits (key TEXT PRIMARY KEY, count INTEGER NOT NULL DEFAULT 1, window_start INTEGER NOT NULL DEFAULT 1, updated_at INTEGER NOT NULL DEFAULT 1)`,
		`INSERT INTO rate_limits(key,count,window_start,updated_at) VALUES ('ip:192.0.2.9:global',7,100,101)`,
		`CREATE TABLE owners (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT 1, last_seen_at INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id TEXT NOT NULL REFERENCES owners(id), kind TEXT NOT NULL, name TEXT, token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL, token_last4 TEXT NOT NULL, token_enc TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT 1, rotated_at INTEGER, expires_at INTEGER, last_used_at INTEGER, revoked_at INTEGER, revoked_reason TEXT)`,
		`INSERT INTO owners(id) VALUES ('owner')`,
		`INSERT INTO api_tokens(owner_id,kind,token_hash,token_prefix,token_last4,token_enc) VALUES ('owner','primary','hash','own_prefix','last','cipher')`,
		`INSERT INTO api_tokens(owner_id,kind,token_hash,token_prefix,token_last4,token_enc) VALUES ('owner','linked','hash2','own_prefix2','last','cipher')`,
	} {
		if _, err := legacy.Exec(statement); err != nil {
			t.Fatalf("prepare legacy schema: %v", err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var primary, linked string
	if err := read.QueryRow(`SELECT scope FROM api_tokens WHERE kind='primary'`).Scan(&primary); err != nil {
		t.Fatal(err)
	}
	if err := read.QueryRow(`SELECT scope FROM api_tokens WHERE kind='linked'`).Scan(&linked); err != nil {
		t.Fatal(err)
	}
	if primary != "global" || linked != "read-write" {
		t.Fatalf("migrated scopes = primary %q, linked %q", primary, linked)
	}
	if store.TokenIDColumn() != "public_id" {
		t.Fatalf("legacy schema public token ID column = %q", store.TokenIDColumn())
	}
	var migratedCount, migratedPrevious int
	if err := read.QueryRow(`SELECT count, prev_count FROM rate_limits WHERE key=?`, "ip:192.0.2.9:global").Scan(&migratedCount, &migratedPrevious); err != nil {
		t.Fatalf("migrate rate-limit schema: %v", err)
	}
	if migratedCount != 7 || migratedPrevious != 0 {
		t.Fatalf("migrated rate counter = (%d,%d), want (7,0)", migratedCount, migratedPrevious)
	}
	rows, err := read.Query(`SELECT public_id FROM api_tokens ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		if len(id) != 36 || id[14] != '7' {
			t.Errorf("migrated public token ID is not UUIDv7: %q", id)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

func TestOpenConfiguredSQLiteAliases(t *testing.T) {
	for _, driver := range []string{"sqlite", "sqlite2", "sqlite3"} {
		t.Run(driver, func(t *testing.T) {
			store, err := OpenConfigured(driver, filepath.Join(t.TempDir(), "server.db"), "", Pool{})
			if err != nil {
				t.Fatal(err)
			}
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWriteRollsBackFailedTransaction(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	wantErr := errors.New("stop transaction")
	err = store.Write(context.Background(), func(tx *sql.Tx) error {
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Write error = %v, want %v", err, wantErr)
	}
}

func TestDatabaseObjectNameMapping(t *testing.T) {
	sqlite := &Store{}
	remote := &Store{remote: true}
	if got := sqlite.DatabaseObjectName("rate_limits"); got != "rate_limits" {
		t.Fatalf("SQLite object name = %q, want rate_limits", got)
	}
	if got := remote.DatabaseObjectName("idx_rate_limits_window"); got != "srv_idx_rate_limits_window" {
		t.Fatalf("remote object name = %q, want srv_idx_rate_limits_window", got)
	}
	statement := remote.MapObjectNames(`CREATE INDEX IF NOT EXISTS idx_rate_limits_window ON rate_limits(window_start)`)
	want := `CREATE INDEX IF NOT EXISTS srv_idx_rate_limits_window ON srv_rate_limits(window_start)`
	if statement != want {
		t.Fatalf("mapped statement = %q, want %q", statement, want)
	}
}

func TestAllowRateLimitPersistsSlidingWindowCounters(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "server.db")
	store, err := OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	start := time.Unix(1_800_000_000, 0).UTC()
	for request := 1; request <= 3; request++ {
		allowed, _, err := store.AllowRateLimit(context.Background(), "ip:192.0.2.1:global", 3, 10*time.Second, 10*time.Second, start)
		if err != nil {
			t.Fatal(err)
		}
		if !allowed {
			t.Fatalf("request %d was unexpectedly limited", request)
		}
	}
	allowed, retryAfter, err := store.AllowRateLimit(context.Background(), "ip:192.0.2.1:global", 3, 10*time.Second, 10*time.Second, start)
	if err != nil {
		t.Fatal(err)
	}
	if allowed || retryAfter <= 0 {
		t.Fatalf("over-limit request allowed=%t retry-after=%s", allowed, retryAfter)
	}

	var count, previousCount int
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := read.QueryRow(`SELECT count, prev_count FROM rate_limits WHERE key=?`, "ip:192.0.2.1:global").Scan(&count, &previousCount); err != nil {
		t.Fatal(err)
	}
	if count != 4 || previousCount != 0 {
		t.Fatalf("persisted rate counter = (%d,%d), want (4,0)", count, previousCount)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	read, err = store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}

	allowed, _, err = store.AllowRateLimit(context.Background(), "ip:192.0.2.1:global", 3, 10*time.Second, 10*time.Second, start.Add(10*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Fatal("previous-window traffic was not included in the sliding counter")
	}
	if err := read.QueryRow(`SELECT count, prev_count FROM rate_limits WHERE key=?`, "ip:192.0.2.1:global").Scan(&count, &previousCount); err != nil {
		t.Fatal(err)
	}
	if count != 1 || previousCount != 4 {
		t.Fatalf("rotated rate counter = (%d,%d), want (1,4)", count, previousCount)
	}
}

func TestRateLimitExceededChecksPersistedSlidingWindow(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0).UTC()
	for i := 0; i < 5; i++ {
		if _, _, err := store.AllowRateLimit(ctx, "ip:192.0.2.4:auth_failures", 5, 900*time.Second, 900*time.Second, start); err != nil {
			t.Fatal(err)
		}
	}
	blocked, err := store.RateLimitExceeded(ctx, "ip:192.0.2.4:auth_failures", 5, 900*time.Second, start)
	if err != nil {
		t.Fatal(err)
	}
	if !blocked {
		t.Fatal("request was not blocked after the failed-authentication limit was reached")
	}
	blocked, err = store.RateLimitExceeded(ctx, "ip:192.0.2.4:auth_failures", 5, 900*time.Second, start.Add(1800*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if blocked {
		t.Fatal("expired failed-authentication window still blocked the request")
	}
}

func TestRateLimitCleanupPreservesConfiguredLongWindow(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0).UTC()
	longWindow := 2 * time.Hour
	allowed, _, err := store.AllowRateLimit(ctx, "ip:192.0.2.5:strict", 1, longWindow, longWindow, start)
	if err != nil || !allowed {
		t.Fatalf("initial long-window request allowed=%t err=%v", allowed, err)
	}
	now := start.Add(time.Hour + time.Minute)
	allowed, _, err = store.AllowRateLimit(ctx, "ip:192.0.2.6:read", 10, time.Minute, longWindow, now)
	if err != nil || !allowed {
		t.Fatalf("unrelated short-window request allowed=%t err=%v", allowed, err)
	}
	allowed, _, err = store.AllowRateLimit(ctx, "ip:192.0.2.5:strict", 1, longWindow, longWindow, now)
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Fatal("cleanup removed a counter before its configured window elapsed")
	}
}

func TestRateLimitCleanupPreservesWeightedPreviousWindow(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0).UTC()
	longWindow := 2 * time.Hour
	allowed, _, err := store.AllowRateLimit(ctx, "ip:192.0.2.7:strict", 1, longWindow, longWindow, start)
	if err != nil || !allowed {
		t.Fatalf("initial long-window request allowed=%t err=%v", allowed, err)
	}
	allowed, _, err = store.AllowRateLimit(ctx, "ip:192.0.2.7:strict", 1, longWindow, longWindow, start.Add(longWindow+time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if allowed {
		t.Fatal("cleanup removed a counter before its weighted previous-window contribution expired")
	}
}

func TestSQLiteConcurrentReadersAndWriters(t *testing.T) {
	store, err := OpenSQLite(filepath.Join(t.TempDir(), "server.db"), Pool{MaxOpen: 25, MaxIdle: 5})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`CREATE TABLE IF NOT EXISTS store_concurrency (id INTEGER PRIMARY KEY, value INTEGER NOT NULL DEFAULT 0)`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	readDB, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var group sync.WaitGroup
	errCh := make(chan error, 40)
	for writer := 0; writer < 20; writer++ {
		group.Add(1)
		go func(id int) {
			defer group.Done()
			for ctx.Err() == nil {
				err := store.Write(ctx, func(tx *sql.Tx) error {
					_, err := tx.ExecContext(ctx, `INSERT INTO store_concurrency(id,value) VALUES (?,1) ON CONFLICT(id) DO UPDATE SET value=value+1`, id)
					return err
				})
				if err != nil && ctx.Err() == nil {
					errCh <- err
					return
				}
			}
		}(writer)
	}
	for reader := 0; reader < 20; reader++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for ctx.Err() == nil {
				var count int
				if err := readDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM store_concurrency`).Scan(&count); err != nil && ctx.Err() == nil {
					errCh <- err
					return
				}
			}
		}()
	}
	group.Wait()
	close(errCh)
	for err := range errCh {
		if strings.Contains(strings.ToLower(err.Error()), "database is locked") || strings.Contains(strings.ToUpper(err.Error()), "SQLITE_BUSY") || strings.Contains(strings.ToUpper(err.Error()), "SQLITE_LOCKED") {
			t.Fatalf("SQLite concurrency contract failed: %v", err)
		}
		t.Errorf("concurrent database operation: %v", err)
	}
}

func TestSQLiteSnapshotAndIntegrityCheck(t *testing.T) {
	databasePath := filepath.Join(t.TempDir(), "source", "server.db")
	store, err := OpenSQLite(databasePath, Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	if err := store.Snapshot(context.Background(), ""); err == nil {
		t.Fatal("empty snapshot destination accepted")
	}
	snapshotPath := filepath.Join(t.TempDir(), "nested", "snapshot.db")
	if err := store.Snapshot(context.Background(), snapshotPath); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(snapshotPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("snapshot permissions = %v, %v", info, err)
	}
	if err := IntegrityCheck(snapshotPath); err != nil {
		t.Fatalf("integrity check: %v", err)
	}
	if err := store.Snapshot(context.Background(), snapshotPath); err == nil {
		t.Fatal("existing snapshot destination accepted")
	}
	if err := IntegrityCheck(""); err == nil {
		t.Fatal("empty database path accepted")
	}
	if err := IntegrityCheck(filepath.Join(t.TempDir(), "missing.db")); err == nil {
		t.Fatal("missing database accepted")
	}
	if err := IntegrityCheck(t.TempDir()); err == nil {
		t.Fatal("directory accepted as a database")
	}
	corrupt := filepath.Join(t.TempDir(), "corrupt.db")
	if err := os.WriteFile(corrupt, []byte("not sqlite"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := IntegrityCheck(corrupt); err == nil {
		t.Fatal("corrupt database passed integrity check")
	}
}

func equalBytes(left, right []byte) bool {
	if len(left) != len(right) {
		return false
	}
	var difference byte
	for index := range left {
		difference |= left[index] ^ right[index]
	}
	return difference == 0
}
