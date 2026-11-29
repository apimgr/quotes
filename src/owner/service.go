package owner

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/database"
)

const defaultMaxActiveLinkedTokens = 25

var (
	ErrTokenNameConflict = errors.New("token name is already in use")
	ErrTokenLimitReached = errors.New("maximum number of active linked tokens reached")
	ErrTokenNotFound     = errors.New("token not found")
)

var base62 = []byte("0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")

type Service struct {
	store         *database.Store
	encryptionKey []byte
	policy        Policy
	usageMu       sync.Mutex
	usage         map[string]usageRecord
}

type Policy struct {
	MaxLinked     int
	CookieMaxAge  time.Duration
	IdlePurgeDays int
}

type usageRecord struct {
	ownerID string
	usedAt  time.Time
}

type Credential struct {
	ID      string
	OwnerID string
	Kind    string
	Scope   string
	Name    string
	Last4   string
	Expires *time.Time
}

type IssuedToken struct {
	ID      string
	OwnerID string
	Kind    string
	Name    string
	Scope   string
	Token   string
}

type TokenSummary struct {
	ID          string     `json:"id"`
	Kind        string     `json:"kind"`
	Scope       string     `json:"scope"`
	Name        string     `json:"name"`
	TokenMasked string     `json:"token_masked"`
	Prefix      string     `json:"-"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Status      string     `json:"status"`
}

func New(store *database.Store, encryptionKey []byte) (*Service, error) {
	return NewWithPolicy(store, encryptionKey, Policy{MaxLinked: defaultMaxActiveLinkedTokens, CookieMaxAge: 365 * 24 * time.Hour})
}

func NewWithPolicy(store *database.Store, encryptionKey []byte, policy Policy) (*Service, error) {
	if store == nil {
		return nil, errors.New("owner token database is required")
	}
	if len(encryptionKey) != 32 {
		return nil, errors.New("owner token encryption key must be 32 bytes")
	}
	if policy.MaxLinked <= 0 {
		policy.MaxLinked = defaultMaxActiveLinkedTokens
	}
	if policy.CookieMaxAge <= 0 {
		policy.CookieMaxAge = 365 * 24 * time.Hour
	}
	if policy.IdlePurgeDays < 0 {
		return nil, errors.New("owner idle purge days cannot be negative")
	}
	return &Service{store: store, encryptionKey: append([]byte(nil), encryptionKey...), policy: policy, usage: make(map[string]usageRecord)}, nil
}

func (s *Service) CookieMaxAge() time.Duration { return s.policy.CookieMaxAge }

// SignTokenView names the single token card permitted to reveal on the next page load.
func (s *Service) SignTokenView(ctx context.Context, id string) (string, error) {
	key, err := s.store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		return "", err
	}
	defer clear(key)
	return id + "." + signWithKey(key, "token-view-v1\x00"+id), nil
}

// VerifyTokenView accepts the active signing key or its seven-day grace key.
func (s *Service) VerifyTokenView(ctx context.Context, value string) (string, bool) {
	parts := strings.Split(value, ".")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", false
	}
	current, err := s.store.Secret(ctx, "cookie_signing_key")
	if err != nil {
		return "", false
	}
	defer clear(current)
	message := "token-view-v1\x00" + parts[0]
	if constantHexEqual(parts[1], signWithKey(current, message)) {
		return parts[0], true
	}
	previous, until, err := s.store.PreviousSecret(ctx, "cookie_signing_key")
	if err != nil || len(previous) != 32 {
		return "", false
	}
	defer clear(previous)
	if time.Now().UTC().Before(until) && constantHexEqual(parts[1], signWithKey(previous, message)) {
		return parts[0], true
	}
	return "", false
}

func signWithKey(key []byte, text string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

func constantHexEqual(left, right string) bool {
	if len(left) != len(right) {
		return false
	}
	leftBytes, leftErr := hex.DecodeString(left)
	rightBytes, rightErr := hex.DecodeString(right)
	return leftErr == nil && rightErr == nil && subtle.ConstantTimeCompare(leftBytes, rightBytes) == 1
}

type CookieMigrationWindow struct {
	StartedAt time.Time `json:"started_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// EnsureCookieMigrationWindow creates the persistent legacy-cookie deadline once.
func (s *Service) EnsureCookieMigrationWindow(ctx context.Context) (CookieMigrationWindow, error) {
	var window CookieMigrationWindow
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		started := time.Now().UTC()
		candidate := CookieMigrationWindow{StartedAt: started, ExpiresAt: started.Add(s.policy.CookieMaxAge)}
		value, err := json.Marshal(candidate)
		if err != nil {
			return fmt.Errorf("encode owner cookie migration window: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`INSERT INTO server_state(key,value) VALUES(?,?) ON CONFLICT(key) DO NOTHING`), "owner_cookie_legacy_window", string(value)); err != nil {
			return fmt.Errorf("initialize owner cookie migration window: %w", err)
		}
		var stored string
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT value FROM server_state WHERE key=?`), "owner_cookie_legacy_window").Scan(&stored); err != nil {
			return fmt.Errorf("read owner cookie migration window: %w", err)
		}
		if err := json.Unmarshal([]byte(stored), &window); err != nil {
			return fmt.Errorf("decode owner cookie migration window: %w", err)
		}
		if window.StartedAt.IsZero() || window.ExpiresAt.IsZero() {
			return errors.New("owner cookie migration window is incomplete")
		}
		window.StartedAt = window.StartedAt.UTC()
		window.ExpiresAt = window.ExpiresAt.UTC()
		return nil
	})
	return window, err
}

func (s *Service) IdlePurgeDays() int { return s.policy.IdlePurgeDays }

func (s *Service) MaxLinked() int { return s.policy.MaxLinked }

// PurgeIdleOwners removes owners whose tokens have not been used within the configured retention.
func (s *Service) PurgeIdleOwners(ctx context.Context) error {
	if s.policy.IdlePurgeDays <= 0 {
		return nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(s.policy.IdlePurgeDays) * 24 * time.Hour).Unix()
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, s.store.MapObjectNames(`SELECT o.id, a.token_prefix, (SELECT COUNT(*) FROM api_tokens WHERE owner_id=o.id) FROM owners o JOIN api_tokens a ON a.owner_id=o.id AND a.kind='primary' WHERE o.last_seen_at<?`), cutoff)
		if err != nil {
			return err
		}
		type candidate struct {
			ownerID, prefix string
			tokens          int
		}
		var candidates []candidate
		for rows.Next() {
			var item candidate
			if err := rows.Scan(&item.ownerID, &item.prefix, &item.tokens); err != nil {
				_ = rows.Close()
				return err
			}
			candidates = append(candidates, item)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, item := range candidates {
			if err := s.writeAuditTx(ctx, tx, item.ownerID, "token.revoked", item.prefix, map[string]interface{}{"scope": "owner", "source": "purge", "tokens": item.tokens, "resources": 0}); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`DELETE FROM owners WHERE id=? AND last_seen_at<?`), item.ownerID, cutoff); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) IssuePrimary(ctx context.Context) (IssuedToken, error) {
	ownerID, err := randomText(16, hex.EncodeToString)
	if err != nil {
		return IssuedToken{}, err
	}
	rawToken, err := generateToken()
	if err != nil {
		return IssuedToken{}, err
	}
	tokenHash := hashToken(rawToken)
	ciphertext, err := s.encrypt(rawToken)
	if err != nil {
		return IssuedToken{}, err
	}
	id, err := newUUIDv7()
	if err != nil {
		return IssuedToken{}, err
	}
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`INSERT INTO owners(id) VALUES (?)`), ownerID); err != nil {
			return fmt.Errorf("create owner: %w", err)
		}
		query := s.store.MapObjectNames(`INSERT INTO api_tokens(id,owner_id,kind,scope,token_hash,token_prefix,token_last4,token_enc) VALUES (?,?,'primary','global',?,?,?,?)`)
		args := []interface{}{id, ownerID, tokenHash, tokenPrefix(rawToken), rawToken[len(rawToken)-4:], ciphertext}
		if s.store.TokenIDColumn() == "public_id" {
			query = s.store.MapObjectNames(`INSERT INTO api_tokens(public_id,owner_id,kind,scope,token_hash,token_prefix,token_last4,token_enc) VALUES (?,?,'primary','global',?,?,?,?)`)
		}
		_, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("create primary token: %w", err)
		}
		return s.writeAuditTx(ctx, tx, ownerID, "token.created", tokenPrefix(rawToken), map[string]interface{}{"source": "issue", "kind": "primary"})
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return IssuedToken{ID: id, OwnerID: ownerID, Kind: "primary", Scope: "global", Token: rawToken}, nil
}

func (s *Service) Authenticate(ctx context.Context, rawToken string) (Credential, error) {
	return s.authenticate(ctx, rawToken, true)
}

// Validate checks a token without recording a use; public page cookie hygiene uses this.
func (s *Service) Validate(ctx context.Context, rawToken string) (Credential, error) {
	return s.authenticate(ctx, rawToken, false)
}

func (s *Service) authenticate(ctx context.Context, rawToken string, recordUse bool) (Credential, error) {
	if !validTokenShape(rawToken) {
		return Credential{}, errors.New("invalid credential")
	}
	readDB, err := s.store.Read(ctx)
	if err != nil {
		return Credential{}, err
	}
	var credential Credential
	var expires sql.NullInt64
	var revoked sql.NullInt64
	err = readDB.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT `+s.store.TokenIDColumn()+`,owner_id,kind,scope,COALESCE(name,''),token_last4,expires_at,revoked_at FROM api_tokens WHERE token_hash=?`), hashToken(rawToken)).Scan(&credential.ID, &credential.OwnerID, &credential.Kind, &credential.Scope, &credential.Name, &credential.Last4, &expires, &revoked)
	if err != nil {
		return Credential{}, errors.New("invalid credential")
	}
	if revoked.Valid || (expires.Valid && expires.Int64 <= time.Now().UTC().Unix()) {
		return Credential{}, errors.New("invalid credential")
	}
	if subtle.ConstantTimeCompare([]byte(credential.Kind), []byte("primary")) != 1 && subtle.ConstantTimeCompare([]byte(credential.Kind), []byte("linked")) != 1 {
		return Credential{}, errors.New("invalid credential")
	}
	if credential.Scope != "read" && credential.Scope != "read-write" && credential.Scope != "global" {
		return Credential{}, errors.New("invalid credential")
	}
	if credential.Kind == "primary" && credential.Scope != "global" {
		return Credential{}, errors.New("invalid credential")
	}
	if expires.Valid {
		value := time.Unix(expires.Int64, 0).UTC()
		credential.Expires = &value
	}
	if recordUse {
		s.queueUsage(credential.ID, credential.OwnerID)
	}
	return credential, nil
}

func (s *Service) FlushUsage(ctx context.Context) error {
	s.usageMu.Lock()
	pending := s.usage
	s.usage = make(map[string]usageRecord)
	s.usageMu.Unlock()
	if len(pending) == 0 {
		return nil
	}
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		for id, record := range pending {
			usedAt := record.usedAt.UTC().Unix()
			if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE api_tokens SET last_used_at=? WHERE `)+s.store.TokenIDColumn()+`=? AND (last_used_at IS NULL OR last_used_at<=?)`, usedAt, id, usedAt-60); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE owners SET last_seen_at=? WHERE id=?`), usedAt, record.ownerID); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		s.usageMu.Lock()
		for id, record := range pending {
			if current, ok := s.usage[id]; !ok || current.usedAt.Before(record.usedAt) {
				s.usage[id] = record
			}
		}
		s.usageMu.Unlock()
	}
	return err
}

func (s *Service) CreateLinked(ctx context.Context, owner Credential, name, scope, expiry string, date ...string) (IssuedToken, error) {
	if owner.Kind != "primary" {
		return IssuedToken{}, errors.New("primary credential required")
	}
	name = strings.TrimSpace(name)
	if scope == "" {
		scope = "read-write"
	}
	if scope != "read" && scope != "read-write" {
		return IssuedToken{}, errors.New("token scope must be read or read-write")
	}
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return IssuedToken{}, errors.New("token name must contain 1 to 64 characters")
	}
	expiresOn := ""
	if len(date) > 0 {
		expiresOn = date[0]
	}
	expiresAt, err := parseExpiryInput(expiry, expiresOn, time.Now().UTC())
	if err != nil {
		return IssuedToken{}, err
	}
	rawToken, err := generateToken()
	if err != nil {
		return IssuedToken{}, err
	}
	ciphertext, err := s.encrypt(rawToken)
	if err != nil {
		return IssuedToken{}, err
	}
	id, err := newUUIDv7()
	if err != nil {
		return IssuedToken{}, err
	}
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT COUNT(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at>strftime('%s','now'))`), owner.OwnerID).Scan(&count); err != nil {
			return err
		}
		if count >= s.policy.MaxLinked {
			return ErrTokenLimitReached
		}
		var duplicate int
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT COUNT(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND name=? AND revoked_at IS NULL`), owner.OwnerID, name).Scan(&duplicate); err != nil {
			return err
		}
		if duplicate != 0 {
			return ErrTokenNameConflict
		}
		query := s.store.MapObjectNames(`INSERT INTO api_tokens(id,owner_id,kind,name,scope,token_hash,token_prefix,token_last4,token_enc,expires_at) VALUES (?,?,'linked',?,?,?,?,?,?,?)`)
		args := []interface{}{id, owner.OwnerID, name, scope, hashToken(rawToken), tokenPrefix(rawToken), rawToken[len(rawToken)-4:], ciphertext, expiresAt}
		if s.store.TokenIDColumn() == "public_id" {
			query = s.store.MapObjectNames(`INSERT INTO api_tokens(public_id,owner_id,kind,name,scope,token_hash,token_prefix,token_last4,token_enc,expires_at) VALUES (?,?,'linked',?,?,?,?,?,?,?)`)
		}
		_, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("create linked token: %w", err)
		}
		return s.writeAuditTx(ctx, tx, owner.OwnerID, "token.created", tokenPrefix(rawToken), map[string]interface{}{"source": "linked", "kind": "linked", "scope": scope})
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return IssuedToken{ID: id, OwnerID: owner.OwnerID, Kind: "linked", Name: name, Scope: scope, Token: rawToken}, nil
}

func (s *Service) List(ctx context.Context, owner Credential) ([]TokenSummary, error) {
	if owner.Kind != "primary" {
		return nil, errors.New("primary credential required")
	}
	readDB, err := s.store.Read(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := readDB.QueryContext(ctx, s.store.MapObjectNames(`SELECT `+s.store.TokenIDColumn()+`,kind,scope,COALESCE(name,''),token_prefix,token_last4,created_at,last_used_at,expires_at,revoked_at FROM api_tokens WHERE owner_id=? ORDER BY kind DESC,created_at,`+s.store.TokenIDColumn()), owner.OwnerID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	result := make([]TokenSummary, 0)
	now := time.Now().UTC().Unix()
	for rows.Next() {
		var item TokenSummary
		var created int64
		var lastUsed, expires, revoked sql.NullInt64
		var last4 string
		if err := rows.Scan(&item.ID, &item.Kind, &item.Scope, &item.Name, &item.Prefix, &last4, &created, &lastUsed, &expires, &revoked); err != nil {
			return nil, err
		}
		item.TokenMasked = "own_••••••••••••••••••••••••" + last4
		item.CreatedAt = time.Unix(created, 0).UTC()
		item.Status = "active"
		if revoked.Valid {
			item.Status = "revoked"
		} else if expires.Valid && expires.Int64 <= now {
			item.Status = "expired"
		}
		if lastUsed.Valid {
			value := time.Unix(lastUsed.Int64, 0).UTC()
			item.LastUsedAt = &value
		}
		if expires.Valid {
			value := time.Unix(expires.Int64, 0).UTC()
			item.ExpiresAt = &value
		}
		result = append(result, item)
	}
	return result, rows.Err()
}

func (s *Service) Reveal(ctx context.Context, owner Credential, id string) (string, error) {
	if owner.Kind != "primary" {
		return "", errors.New("primary credential required")
	}
	token, err := s.TokenForDisplay(ctx, owner, id)
	if err != nil {
		return "", err
	}
	readDB, err := s.store.Read(ctx)
	if err != nil {
		return "", err
	}
	var prefix string
	if err := readDB.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT token_prefix FROM api_tokens WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND revoked_at IS NULL`, id, owner.OwnerID).Scan(&prefix); err != nil {
		return "", errors.New("token not found")
	}
	if err := s.audit(ctx, owner.OwnerID, "token.revealed", prefix, map[string]interface{}{"token_id": id}); err != nil {
		return "", err
	}
	return token, nil
}

// TokenForDisplay decrypts one owned token for a short-lived page view without creating an audit event.
func (s *Service) TokenForDisplay(ctx context.Context, owner Credential, id string) (string, error) {
	if owner.Kind != "primary" {
		return "", errors.New("primary credential required")
	}
	readDB, err := s.store.Read(ctx)
	if err != nil {
		return "", err
	}
	var encrypted string
	if err := readDB.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT token_enc FROM api_tokens WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND revoked_at IS NULL`, id, owner.OwnerID).Scan(&encrypted); err != nil {
		return "", errors.New("token not found")
	}
	token, usedPrevious, err := s.decryptWithGrace(encrypted)
	if err != nil {
		return "", err
	}
	if usedPrevious {
		rotated, err := s.encrypt(token)
		if err != nil {
			return "", err
		}
		if err := s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE api_tokens SET token_enc=? WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND token_enc=?`, rotated, id, owner.OwnerID, encrypted)
			return err
		}); err != nil {
			return "", err
		}
	}
	return token, nil
}

func (s *Service) Rotate(ctx context.Context, owner Credential, id string) (IssuedToken, error) {
	if owner.Kind != "primary" {
		return IssuedToken{}, errors.New("primary credential required")
	}
	rawToken, err := generateToken()
	if err != nil {
		return IssuedToken{}, err
	}
	ciphertext, err := s.encrypt(rawToken)
	if err != nil {
		return IssuedToken{}, err
	}
	var kind, name, scope string
	err = s.store.Write(ctx, func(tx *sql.Tx) error {
		var tokenOwner string
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT owner_id,kind,COALESCE(name,''),scope FROM api_tokens WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND revoked_at IS NULL`, id, owner.OwnerID).Scan(&tokenOwner, &kind, &name, &scope); err != nil {
			return errors.New("token not found")
		}
		if kind == "primary" && id != owner.ID {
			return errors.New("primary credential required")
		}
		if _, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE api_tokens SET token_hash=?,token_prefix=?,token_last4=?,token_enc=?,rotated_at=strftime('%s','now') WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=?`, hashToken(rawToken), tokenPrefix(rawToken), rawToken[len(rawToken)-4:], ciphertext, id, tokenOwner); err != nil {
			return err
		}
		return s.writeAuditTx(ctx, tx, tokenOwner, "token.rotated", tokenPrefix(rawToken), map[string]interface{}{"kind": kind, "token_id": id})
	})
	if err != nil {
		return IssuedToken{}, err
	}
	return IssuedToken{ID: id, OwnerID: owner.OwnerID, Kind: kind, Name: name, Scope: scope, Token: rawToken}, nil
}

func (s *Service) UpdateLinked(ctx context.Context, owner Credential, id string, name, expiry string, date ...string) error {
	if owner.Kind != "primary" {
		return errors.New("primary credential required")
	}
	name = strings.TrimSpace(name)
	if name != "" && utf8.RuneCountInString(name) > 64 {
		return errors.New("token name must contain 1 to 64 characters")
	}
	expiresOn := ""
	if len(date) > 0 {
		expiresOn = date[0]
	}
	if name == "" && expiry == "" && expiresOn == "" {
		return errors.New("at least one token field is required")
	}
	expiresAt, err := parseExpiryInput(expiry, expiresOn, time.Now().UTC())
	if err != nil {
		return err
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		var duplicate int
		if name != "" {
			if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT COUNT(*) FROM api_tokens WHERE owner_id=? AND kind='linked' AND name=? AND `)+s.store.TokenIDColumn()+`<>? AND revoked_at IS NULL`, owner.OwnerID, name, id).Scan(&duplicate); err != nil {
				return err
			}
		}
		if duplicate != 0 {
			return ErrTokenNameConflict
		}
		query := s.store.DatabaseObjectName("api_tokens")
		query = `UPDATE ` + query + ` SET `
		sets := make([]string, 0, 2)
		args := make([]interface{}, 0, 5)
		if name != "" {
			sets = append(sets, "name=?")
			args = append(args, name)
		}
		if expiry != "" || expiresOn != "" {
			sets = append(sets, "expires_at=?")
			args = append(args, expiresAt)
		}
		query += strings.Join(sets, ",") + ` WHERE ` + s.store.TokenIDColumn() + `=? AND owner_id=? AND kind='linked' AND revoked_at IS NULL`
		args = append(args, id, owner.OwnerID)
		result, err := tx.ExecContext(ctx, s.store.MapObjectNames(query), args...)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return ErrTokenNotFound
		}
		return nil
	})
}

func (s *Service) RevokeLinked(ctx context.Context, owner Credential, id string) error {
	if owner.Kind != "primary" {
		return errors.New("primary credential required")
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		var prefix string
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT token_prefix FROM api_tokens WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND kind='linked' AND revoked_at IS NULL`, id, owner.OwnerID).Scan(&prefix); err != nil {
			return errors.New("token not found")
		}
		result, err := tx.ExecContext(ctx, s.store.MapObjectNames(`UPDATE api_tokens SET revoked_at=strftime('%s','now'),revoked_reason='owner' WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND kind='linked' AND revoked_at IS NULL`, id, owner.OwnerID)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return errors.New("token not found")
		}
		return s.writeAuditTx(ctx, tx, owner.OwnerID, "token.revoked", prefix, map[string]interface{}{"kind": "linked", "source": "owner", "token_id": id})
	})
}

func (s *Service) RevokePrimary(ctx context.Context, owner Credential, confirmation string) error {
	return s.RevokePrimaryFrom(ctx, owner, confirmation, "web")
}

func (s *Service) RevokePrimaryFrom(ctx context.Context, owner Credential, confirmation, source string) error {
	if owner.Kind != "primary" || len(confirmation) != 4 || subtle.ConstantTimeCompare([]byte(confirmation), []byte(owner.Last4)) != 1 {
		return errors.New("confirmation did not match")
	}
	if source != "web" && source != "api" && source != "cli" {
		return errors.New("invalid revocation source")
	}
	return s.store.Write(ctx, func(tx *sql.Tx) error {
		var prefix string
		var tokenCount int
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT token_prefix FROM api_tokens WHERE `)+s.store.TokenIDColumn()+`=? AND owner_id=? AND kind='primary'`, owner.ID, owner.OwnerID).Scan(&prefix); err != nil {
			return errors.New("owner not found")
		}
		if err := tx.QueryRowContext(ctx, s.store.MapObjectNames(`SELECT COUNT(*) FROM api_tokens WHERE owner_id=?`), owner.OwnerID).Scan(&tokenCount); err != nil {
			return err
		}
		if err := s.writeAuditTx(ctx, tx, owner.OwnerID, "token.revoked", prefix, map[string]interface{}{"scope": "owner", "source": source, "tokens": tokenCount, "resources": 0}); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, s.store.MapObjectNames(`DELETE FROM owners WHERE id=?`), owner.OwnerID)
		if err != nil {
			return err
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return errors.New("owner not found")
		}
		return nil
	})
}

func (s *Service) Restore(ctx context.Context, rawToken string) (Credential, error) {
	credential, err := s.Authenticate(ctx, rawToken)
	if err != nil || credential.Kind != "primary" {
		return Credential{}, errors.New("invalid primary token")
	}
	if err := s.audit(ctx, credential.OwnerID, "token.restored", tokenPrefix(rawToken), map[string]interface{}{"source": "web"}); err != nil {
		return Credential{}, err
	}
	return credential, nil
}

func (s *Service) audit(ctx context.Context, ownerID, action, prefix string, details map[string]interface{}) error {
	return s.store.Write(ctx, func(tx *sql.Tx) error { return s.writeAuditTx(ctx, tx, ownerID, action, prefix, details) })
}

func (s *Service) writeAuditTx(ctx context.Context, tx *sql.Tx, ownerID, action, prefix string, details map[string]interface{}) error {
	if details == nil {
		details = make(map[string]interface{})
	}
	details["owner_id"] = ownerID
	details["token_prefix"] = prefix
	encoded, err := json.Marshal(details)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, s.store.MapObjectNames(`INSERT INTO audit_log(level,category,action,target_type,target_id,details,success) VALUES ('info','security',?,'token',?,?,1)`), action, prefix, string(encoded))
	return err
}

func (s *Service) queueUsage(id string, ownerID string) {
	s.usageMu.Lock()
	defer s.usageMu.Unlock()
	now := time.Now().UTC()
	if previous, ok := s.usage[id]; ok && now.Sub(previous.usedAt) < time.Minute {
		return
	}
	s.usage[id] = usageRecord{ownerID: ownerID, usedAt: now}
}

func newUUIDv7() (string, error) {
	var value [16]byte
	if _, err := rand.Read(value[:]); err != nil {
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

func (s *Service) encrypt(value string) (string, error) {
	key := s.currentEncryptionKey()
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(value), nil)
	return base64.RawURLEncoding.EncodeToString(sealed), nil
}

func (s *Service) decryptWithGrace(value string) (string, bool, error) {
	currentKey, previousKey, previousUntil := s.rotationEncryptionKeys()
	defer clear(currentKey)
	defer clear(previousKey)
	sealed, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil {
		return "", false, errors.New("stored token could not be decrypted")
	}
	open := func(key []byte) ([]byte, error) {
		block, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCM(block)
		if err != nil {
			return nil, err
		}
		if len(sealed) < aead.NonceSize()+aead.Overhead() {
			return nil, errors.New("stored token could not be decrypted")
		}
		return aead.Open(nil, sealed[:aead.NonceSize()], sealed[aead.NonceSize():], nil)
	}
	plain, err := open(currentKey)
	if err == nil {
		return string(plain), false, nil
	}
	if len(previousKey) == 32 && time.Now().UTC().Before(previousUntil) {
		plain, previousErr := open(previousKey)
		if previousErr == nil {
			return string(plain), true, nil
		}
	}
	return "", false, errors.New("stored token could not be decrypted")
}

func (s *Service) currentEncryptionKey() []byte {
	if key, err := config.ReadEncryptionKey(config.SecretsFilePath()); err == nil {
		return key
	}
	return append([]byte(nil), s.encryptionKey...)
}

func (s *Service) rotationEncryptionKeys() ([]byte, []byte, time.Time) {
	current := s.currentEncryptionKey()
	if wrapped, until, err := s.store.PreviousSecretValue(context.Background(), "encryption_key"); err == nil && wrapped != "" && time.Now().UTC().Before(until) {
		encoded, err := config.DecryptSecretValue(wrapped, current)
		if err == nil {
			if previous, err := base64.StdEncoding.DecodeString(encoded); err == nil && len(previous) == 32 {
				return current, previous, until
			}
		}
	}
	return current, nil, time.Time{}
}

func generateToken() (string, error) {
	data := make([]byte, 32)
	for index := 0; index < len(data); {
		var random [64]byte
		if _, err := rand.Read(random[:]); err != nil {
			return "", err
		}
		for _, value := range random {
			if value >= 248 {
				continue
			}
			data[index] = base62[int(value)%len(base62)]
			index++
			if index == len(data) {
				break
			}
		}
	}
	return "own_" + string(data), nil
}

func randomText(size int, encode func([]byte) string) (string, error) {
	data := make([]byte, size)
	if _, err := rand.Read(data); err != nil {
		return "", err
	}
	return encode(data), nil
}

func validTokenShape(token string) bool {
	if len(token) != 36 || !strings.HasPrefix(token, "own_") {
		return false
	}
	for _, value := range []byte(token[4:]) {
		if !strings.ContainsRune(string(base62), rune(value)) {
			return false
		}
	}
	return true
}

func hashToken(token string) string {
	hash := sha256.Sum256([]byte(token))
	return hex.EncodeToString(hash[:])
}

func tokenPrefix(token string) string {
	if len(token) < 12 {
		return token
	}
	return token[:12]
}

func parseExpiry(value string, now time.Time) (*int64, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "never":
		return nil, nil
	case "7d":
		return int64Pointer(now.Add(7 * 24 * time.Hour).Unix()), nil
	case "30d":
		return int64Pointer(now.Add(30 * 24 * time.Hour).Unix()), nil
	case "90d":
		return int64Pointer(now.Add(90 * 24 * time.Hour).Unix()), nil
	case "1y":
		return int64Pointer(now.AddDate(1, 0, 0).Unix()), nil
	default:
		return nil, errors.New("expiry must be never, 7d, 30d, 90d, or 1y")
	}
}

func parseExpiryInput(expiry, expiresOn string, now time.Time) (*int64, error) {
	if strings.TrimSpace(expiry) != "" && strings.TrimSpace(expiresOn) != "" {
		return nil, errors.New("expires and expires_on cannot both be set")
	}
	if strings.TrimSpace(expiresOn) == "" {
		return parseExpiry(expiry, now)
	}
	date, err := time.Parse("2006-01-02", strings.TrimSpace(expiresOn))
	if err != nil {
		return nil, errors.New("expires_on must be a YYYY-MM-DD UTC date")
	}
	date = date.UTC()
	today := now.UTC().Truncate(24 * time.Hour)
	if date.Before(today) {
		return nil, errors.New("expires_on must be today or later in UTC")
	}
	return int64Pointer(date.AddDate(0, 0, 1).Unix()), nil
}

func int64Pointer(value int64) *int64 { return &value }
