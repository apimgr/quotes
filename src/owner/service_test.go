package owner

import (
	"context"
	"database/sql"
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/database"
)

func TestTokenViewCookieSignatureUsesGraceKey(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	service, err := New(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	oldKey, err := store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		t.Fatal(err)
	}
	defer clear(oldKey)
	signed, err := service.SignTokenView(ctx, "primary")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	newKey := make([]byte, 32)
	for index := range newKey {
		newKey[index] = byte(index + 1)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('cookie_signing_key_previous',?,?)`, base64.StdEncoding.EncodeToString(oldKey), now.Format(time.RFC3339Nano)); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('cookie_signing_key_previous_until',?,?)`, now.Add(7*24*time.Hour).Format(time.RFC3339Nano), now.Format(time.RFC3339Nano)); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE app_secrets SET value=?,updated_at=? WHERE name='cookie_signing_key'`, base64.StdEncoding.EncodeToString(newKey), now.Format(time.RFC3339Nano))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if id, ok := service.VerifyTokenView(ctx, signed); !ok || id != "primary" {
		t.Fatalf("previous cookie signature rejected: id=%q ok=%t", id, ok)
	}
	if _, ok := service.VerifyTokenView(ctx, "primary.invalid"); ok {
		t.Fatal("unsigned token-view cookie accepted")
	}
}

func TestOwnerAndLinkedTokenLifecycle(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	service, err := New(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	primary, err := service.IssuePrimary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(primary.ID) != 36 || primary.ID[14] != '7' {
		t.Fatalf("primary token ID is not UUIDv7: %q", primary.ID)
	}
	owner, err := service.Authenticate(ctx, primary.Token)
	if err != nil || owner.Kind != "primary" || owner.Scope != "global" || owner.OwnerID != primary.OwnerID {
		t.Fatalf("authenticate primary: owner=%+v err=%v", owner, err)
	}
	linked, err := service.CreateLinked(ctx, owner, "MCP client", "read-write", "90d")
	if err != nil {
		t.Fatal(err)
	}
	if len(linked.ID) != 36 || linked.ID[14] != '7' {
		t.Fatalf("linked token ID is not UUIDv7: %q", linked.ID)
	}
	if strings.Contains(linked.Token, " ") || !validTokenShape(linked.Token) {
		t.Fatalf("invalid linked token shape: %q", linked.Token)
	}
	linkedCredential, err := service.Authenticate(ctx, linked.Token)
	if err != nil || linkedCredential.Kind != "linked" || linkedCredential.Scope != "read-write" {
		t.Fatalf("authenticate linked token: credential=%+v err=%v", linkedCredential, err)
	}
	if _, err := service.CreateLinked(ctx, linkedCredential, "secondary", "read-write", "never"); err == nil {
		t.Fatal("linked token managed other linked tokens")
	}
	listed, err := service.List(ctx, owner)
	if err != nil || len(listed) != 2 {
		t.Fatalf("list tokens: count=%d err=%v", len(listed), err)
	}
	for _, item := range listed {
		if strings.Contains(item.TokenMasked, primary.Token) || strings.Contains(item.TokenMasked, linked.Token) {
			t.Fatalf("token list exposed a raw credential: %+v", item)
		}
		if !strings.Contains(item.TokenMasked, "••") || item.Prefix == "" {
			t.Fatalf("token list is missing masked/prefix metadata: %+v", item)
		}
	}
	rotated, err := service.Rotate(ctx, owner, linked.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, linked.Token); err == nil {
		t.Fatal("rotated linked token remained valid")
	}
	if _, err := service.Authenticate(ctx, rotated.Token); err != nil {
		t.Fatalf("rotated linked token is invalid: %v", err)
	}
	if err := service.UpdateLinked(ctx, owner, linked.ID, "Renamed client", "30d"); err != nil {
		t.Fatal(err)
	}
	if err := service.RevokeLinked(ctx, owner, linked.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, rotated.Token); err == nil {
		t.Fatal("revoked linked token remained valid")
	}
	if err := service.RevokePrimary(ctx, owner, owner.Last4); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, primary.Token); err == nil {
		t.Fatal("revoked primary token remained valid")
	}
}

func TestOwnerTokenExpiryValues(t *testing.T) {
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	for _, expiry := range []string{"never", "7d", "30d", "90d", "1y"} {
		if _, err := parseExpiry(expiry, now); err != nil {
			t.Errorf("parse expiry %q: %v", expiry, err)
		}
	}
	if _, err := parseExpiry("invalid", now); err == nil {
		t.Fatal("invalid expiry was accepted")
	}
}

func TestOwnerServiceUsesLegacyPublicTokenIDs(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), "legacy.db")
	legacy, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	for _, statement := range []string{
		`CREATE TABLE owners (id TEXT PRIMARY KEY, created_at INTEGER NOT NULL DEFAULT 1, last_seen_at INTEGER NOT NULL DEFAULT 1)`,
		`CREATE TABLE api_tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id TEXT NOT NULL REFERENCES owners(id), kind TEXT NOT NULL, name TEXT, token_hash TEXT NOT NULL UNIQUE, token_prefix TEXT NOT NULL, token_last4 TEXT NOT NULL, token_enc TEXT NOT NULL, created_at INTEGER NOT NULL DEFAULT 1, rotated_at INTEGER, expires_at INTEGER, last_used_at INTEGER, revoked_at INTEGER, revoked_reason TEXT)`,
	} {
		if _, err := legacy.Exec(statement); err != nil {
			t.Fatalf("create legacy database: %v", err)
		}
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := database.OpenSQLite(databasePath, database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service, err := New(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	primary, err := service.IssuePrimary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	credential, err := service.Authenticate(ctx, primary.Token)
	if err != nil || credential.ID != primary.ID || len(credential.ID) != 36 {
		t.Fatalf("legacy primary public id = %q (issued %q), %v", credential.ID, primary.ID, err)
	}
	linked, err := service.CreateLinked(ctx, credential, "legacy client", "read", "never")
	if err != nil {
		t.Fatal(err)
	}
	listed, err := service.List(ctx, credential)
	if err != nil || len(listed) != 2 || listed[0].ID == "1" || listed[1].ID == "2" {
		t.Fatalf("legacy token list exposed integer IDs: %+v, %v", listed, err)
	}
	if _, err := service.Authenticate(ctx, linked.Token); err != nil {
		t.Fatalf("authenticate linked token in legacy schema: %v", err)
	}
}

func TestParseExpiryInputUsesUTCWholeDates(t *testing.T) {
	now := time.Date(2026, time.November, 27, 19, 30, 0, 0, time.FixedZone("offset", 5*60*60))
	got, err := parseExpiryInput("", "2026-11-27", now)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, time.November, 28, 0, 0, 0, 0, time.UTC).Unix()
	if got == nil || *got != want {
		t.Fatalf("date expiry = %v, want UTC midnight %d", got, want)
	}
	for _, input := range []struct{ expiry, date string }{{"7d", "2026-11-27"}, {"", "2026-11-26"}, {"", "not-a-date"}} {
		if _, err := parseExpiryInput(input.expiry, input.date, now); err == nil {
			t.Errorf("parseExpiryInput(%q, %q) accepted invalid combination", input.expiry, input.date)
		}
	}
}

func TestLinkedTokenScopeValidation(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	service, err := New(store, []byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatal(err)
	}
	primary, err := service.IssuePrimary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := service.Authenticate(ctx, primary.Token)
	if err != nil {
		t.Fatal(err)
	}
	read, err := service.CreateLinked(ctx, owner, "read-only", "read", "never")
	if err != nil {
		t.Fatal(err)
	}
	credential, err := service.Authenticate(ctx, read.Token)
	if err != nil || credential.Scope != "read" {
		t.Fatalf("read token scope = %q, err = %v", credential.Scope, err)
	}
	if _, err := service.CreateLinked(ctx, owner, "global", "global", "never"); err == nil {
		t.Fatal("linked token accepted global scope")
	}
	items, err := service.List(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[0].Scope != "global" || items[1].Scope != "read" {
		t.Fatalf("token scopes not represented in list: %+v", items)
	}
}

func TestTokenPolicyAuthorizationAndUsageBranches(t *testing.T) {
	ctx := context.Background()
	if _, err := New(nil, []byte("0123456789abcdef0123456789abcdef")); err == nil {
		t.Fatal("owner service accepted a nil database")
	}
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	key := []byte("0123456789abcdef0123456789abcdef")
	if _, err := NewWithPolicy(store, []byte("short"), Policy{}); err == nil {
		t.Fatal("owner service accepted a short encryption key")
	}
	if _, err := NewWithPolicy(store, key, Policy{IdlePurgeDays: -1}); err == nil {
		t.Fatal("owner service accepted a negative idle-purge policy")
	}
	service, err := NewWithPolicy(store, key, Policy{MaxLinked: 1, CookieMaxAge: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	if service.CookieMaxAge() != time.Hour || service.IdlePurgeDays() != 0 {
		t.Fatal("owner policy accessors returned unexpected values")
	}
	primary, err := service.IssuePrimary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	owner, err := service.Authenticate(ctx, primary.Token)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := service.Validate(ctx, primary.Token); err != nil || got.OwnerID != owner.OwnerID {
		t.Fatalf("validate primary credential: %+v, %v", got, err)
	}
	if _, err := service.Restore(ctx, primary.Token); err != nil {
		t.Fatalf("restore primary credential: %v", err)
	}
	if _, err := service.Authenticate(ctx, "not-a-token"); err == nil {
		t.Fatal("malformed token was accepted")
	}
	if _, err := service.CreateLinked(ctx, Credential{Kind: "linked", OwnerID: owner.OwnerID}, "client", "read-write", "never"); err == nil {
		t.Fatal("linked credential managed other tokens")
	}
	for _, test := range []struct{ name, expiry string }{
		{name: "", expiry: "never"},
		{name: strings.Repeat("x", 65), expiry: "never"},
		{name: "client", expiry: "invalid"},
	} {
		if _, err := service.CreateLinked(ctx, owner, test.name, "read-write", test.expiry); err == nil {
			t.Errorf("CreateLinked(%q, %q) accepted invalid input", test.name, test.expiry)
		}
	}
	linked, err := service.CreateLinked(ctx, owner, "client", "read-write", "7d")
	if err != nil {
		t.Fatal(err)
	}
	linkedOwner, err := service.Authenticate(ctx, linked.Token)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateLinked(ctx, owner, "second", "read-write", "never"); err == nil {
		t.Fatal("linked-token limit was ignored")
	}
	if _, err := service.List(ctx, linkedOwner); err == nil {
		t.Fatal("linked credential listed owner tokens")
	}
	if _, err := service.Rotate(ctx, linkedOwner, linked.ID); err == nil {
		t.Fatal("linked credential rotated a token")
	}
	if _, err := service.Reveal(ctx, linkedOwner, linked.ID); err == nil {
		t.Fatal("linked credential revealed a token")
	}
	if _, err := service.TokenForDisplay(ctx, linkedOwner, linked.ID); err == nil {
		t.Fatal("linked credential displayed a token")
	}
	if err := service.UpdateLinked(ctx, linkedOwner, linked.ID, "renamed", "never"); err == nil {
		t.Fatal("linked credential updated a token")
	}
	if err := service.RevokeLinked(ctx, linkedOwner, linked.ID); err == nil {
		t.Fatal("linked credential revoked a token")
	}
	if err := service.RevokePrimaryFrom(ctx, owner, "bad", "web"); err == nil {
		t.Fatal("primary token accepted an incorrect confirmation")
	}
	if err := service.RevokePrimaryFrom(ctx, owner, owner.Last4, "invalid"); err == nil {
		t.Fatal("primary token accepted an invalid revocation source")
	}
	if _, err := service.Restore(ctx, linked.Token); err == nil {
		t.Fatal("linked token restored an owner session")
	}
	if err := service.FlushUsage(ctx); err != nil {
		t.Fatal(err)
	}
	read, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var used sql.NullInt64
	if err := read.QueryRowContext(ctx, `SELECT last_used_at FROM api_tokens WHERE id=?`, primary.ID).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if !used.Valid {
		t.Fatal("authentication usage was not flushed")
	}
	if err := service.FlushUsage(ctx); err != nil {
		t.Fatalf("empty usage flush: %v", err)
	}
}

func TestIdleOwnerPurgeRemovesTokensAndAudits(t *testing.T) {
	ctx := context.Background()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	service, err := NewWithPolicy(store, []byte("0123456789abcdef0123456789abcdef"), Policy{MaxLinked: 25, CookieMaxAge: 24 * time.Hour, IdlePurgeDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	issued, err := service.IssuePrimary(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE owners SET last_seen_at=strftime('%s','now')-172800 WHERE id=?`, issued.OwnerID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.PurgeIdleOwners(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Authenticate(ctx, issued.Token); err == nil {
		t.Fatal("purged owner token remained valid")
	}
	read, err := store.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var events int
	if err := read.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE action='token.revoked' AND target_type='token'`).Scan(&events); err != nil {
		t.Fatal(err)
	}
	if events != 1 {
		t.Fatalf("purge audit count=%d, want 1", events)
	}
}
