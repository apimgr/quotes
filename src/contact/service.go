package contact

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
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/config"
)

const securityIDWindow = 48 * time.Hour

type Store interface {
	Read(context.Context) (*sql.DB, error)
	Write(context.Context, func(*sql.Tx) error) error
	Secret(context.Context, string) ([]byte, error)
}

type Email struct {
	From        string
	To          string
	ReplyTo     string
	Subject     string
	Body        string
	Attachment  []byte
	ContentType string
}

type Mailer interface {
	Send(context.Context, Email) error
}

type PGPEncryptor interface {
	Encrypt(context.Context, []byte, string) ([]byte, error)
}

type CaptchaProvider string

const (
	CaptchaSimple    CaptchaProvider = "simple"
	CaptchaRecaptcha CaptchaProvider = "recaptcha"
	CaptchaHcaptcha  CaptchaProvider = "hcaptcha"
)

type Options struct {
	Configured          bool
	Enabled             bool
	AppName             string
	FQDN                string
	DefaultLanguage     string
	From                string
	AbuseRecipient      string
	GeneralRecipient    string
	DPORecipient        string
	SecurityRecipient   string
	ReportURL           string
	EncryptionKey       []byte
	Mailer              Mailer
	ProjectPGP          PGPEncryptor
	ResearcherPGP       PGPEncryptor
	Captcha             CaptchaProvider
	CaptchaSiteKey      string
	CaptchaSecretKey    string
	CaptchaHTTPClient   *http.Client
	MinFillSeconds      int
	MaxAgeSeconds       int
	ReviewMinSeconds    int
	ReviewMaxSeconds    int
	ChallengeTTL        time.Duration
	PerIP               int
	PerEmail            int
	Global              int
	Window              time.Duration
	Strikes             int
	BanDuration         time.Duration
	DuplicateWindow     time.Duration
	MaxLinks            int
	RejectMarkup        bool
	BlockedWords        []string
	BlockedEmailDomains []string
	Translate           func(language, key string) string
	SecurityKeyLockPath string
}

type Service struct {
	store              Store
	opts               Options
	installationSecret []byte
	previousSecret     []byte
	previousUntil      time.Time
	secretMu           sync.RWMutex
	mu                 sync.Mutex
	used               map[string]time.Time
	limits             map[string]rateEntry
	strikes            map[string]strikeEntry
	duplicates         map[string]time.Time
}

var securityReportKeyRotationMu sync.Mutex

// LockSecurityReportKeyRotation serializes report encryption and persistence
// with project PGP key rotation. The returned function releases the lock.
func LockSecurityReportKeyRotation(path string) (func(), error) {
	securityReportKeyRotationMu.Lock()
	var once sync.Once
	if strings.TrimSpace(path) == "" {
		return func() { once.Do(securityReportKeyRotationMu.Unlock) }, nil
	}
	file, err := acquireSecurityRotationLock(path)
	if err != nil {
		securityReportKeyRotationMu.Unlock()
		return nil, err
	}
	return func() {
		once.Do(func() {
			_ = releaseSecurityRotationLock(file)
			securityReportKeyRotationMu.Unlock()
		})
	}, nil
}

func (s *Service) mapObjectNames(statement string) string {
	if mapper, ok := s.store.(interface{ MapObjectNames(string) string }); ok {
		return mapper.MapObjectNames(statement)
	}
	return statement
}

type rateEntry struct {
	start time.Time
	count int
}
type strikeEntry struct {
	start       time.Time
	count       int
	bannedUntil time.Time
}

type Challenge struct {
	ID       string `json:"captcha_id"`
	Question string `json:"question"`
}

func (s *Service) CaptchaSettings() (CaptchaProvider, string) {
	if s == nil || s.opts.Captcha == "" {
		return CaptchaSimple, ""
	}
	return s.opts.Captcha, s.opts.CaptchaSiteKey
}

type SecurityReport struct {
	Name             string
	Email            string
	ResearcherGPG    string
	Component        string
	Endpoint         string
	Severity         string
	Summary          string
	Steps            string
	Impact           string
	SuggestedFix     string
	CVERequested     bool
	DisclosureDays   int
	CreditPreference string
	CreditHandle     string
	Agreement        bool
	UserAgent        string
	AppVersion       string
	CommitHash       string
	Timestamp        time.Time
	Language         string `json:"-"`
}

type SecuritySubmission struct {
	TrackingID string `json:"tracking_id"`
	StatusURL  string `json:"status_url"`
	AckSent    bool   `json:"ack_sent"`
	Notified   bool   `json:"-"`
}

type SecurityStatus struct {
	Status         string `json:"status"`
	Comment        string `json:"comment,omitempty"`
	DisclosureDate string `json:"disclosure_date,omitempty"`
}

type ThanksEntry struct {
	Credit   string `json:"credit"`
	Date     string `json:"date"`
	Severity string `json:"severity"`
}

func DefaultOptions() Options {
	return Options{Configured: true, Enabled: true, MinFillSeconds: 3, MaxAgeSeconds: 43200, ReviewMinSeconds: 2, ReviewMaxSeconds: 900, ChallengeTTL: 10 * time.Minute, PerIP: 5, PerEmail: 3, Global: 60, Window: time.Hour, Strikes: 3, BanDuration: 24 * time.Hour, DuplicateWindow: 24 * time.Hour, MaxLinks: 10, RejectMarkup: true}
}

func New(ctx context.Context, store Store, options Options) (*Service, error) {
	if store == nil {
		return nil, errors.New("contact database is required")
	}
	if strings.TrimSpace(options.AppName) == "" {
		options.AppName = "Quotes API"
	}
	if !options.Configured {
		defaults := DefaultOptions()
		if options.MinFillSeconds == 0 {
			options.MinFillSeconds = defaults.MinFillSeconds
		}
		if options.MaxAgeSeconds == 0 {
			options.MaxAgeSeconds = defaults.MaxAgeSeconds
		}
		if options.ReviewMinSeconds == 0 {
			options.ReviewMinSeconds = defaults.ReviewMinSeconds
		}
		if options.ReviewMaxSeconds == 0 {
			options.ReviewMaxSeconds = defaults.ReviewMaxSeconds
		}
		if options.ChallengeTTL == 0 {
			options.ChallengeTTL = defaults.ChallengeTTL
		}
		if options.PerIP == 0 {
			options.PerIP = defaults.PerIP
		}
		if options.PerEmail == 0 {
			options.PerEmail = defaults.PerEmail
		}
		if options.Global == 0 {
			options.Global = defaults.Global
		}
		if options.Window == 0 {
			options.Window = defaults.Window
		}
		if options.Strikes == 0 {
			options.Strikes = defaults.Strikes
		}
		if options.BanDuration == 0 {
			options.BanDuration = defaults.BanDuration
		}
		if options.DuplicateWindow == 0 {
			options.DuplicateWindow = defaults.DuplicateWindow
		}
		if options.MaxLinks == 0 {
			options.MaxLinks = defaults.MaxLinks
		}
		if !options.RejectMarkup {
			options.RejectMarkup = defaults.RejectMarkup
		}
		options.Configured = true
	}
	if len(options.EncryptionKey) != 32 {
		return nil, errors.New("contact encryption key must be 32 bytes")
	}
	installation, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		return nil, fmt.Errorf("load contact installation secret: %w", err)
	}
	var previous []byte
	var previousUntil time.Time
	if rotationStore, ok := store.(interface {
		PreviousSecret(context.Context, string) ([]byte, time.Time, error)
	}); ok {
		previous, previousUntil, _ = rotationStore.PreviousSecret(ctx, "installation_secret")
	}
	s := &Service{store: store, opts: options, installationSecret: installation, previousSecret: previous, previousUntil: previousUntil, used: make(map[string]time.Time), limits: make(map[string]rateEntry), strikes: make(map[string]strikeEntry), duplicates: make(map[string]time.Time)}
	return s, nil
}

func (s *Service) Enabled() bool         { return s != nil && s.opts.Enabled }
func (s *Service) ReviewMinSeconds() int { return s.opts.ReviewMinSeconds }

func (s *Service) SpamBlocked(ip, reason string, now time.Time, onionOrI2P bool) {
	if s == nil || ip == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if onionOrI2P || s.opts.Strikes <= 0 {
		return
	}
	entry := s.strikes[ip]
	if entry.start.IsZero() || now.Sub(entry.start) >= s.opts.Window {
		entry = strikeEntry{start: now}
	}
	entry.count++
	if entry.count >= s.opts.Strikes {
		entry.bannedUntil = now.Add(s.opts.BanDuration)
	}
	s.strikes[ip] = entry
}

func (s *Service) CheckRate(ip, email string, now time.Time, onionOrI2P bool) (bool, time.Duration, string) {
	if s == nil {
		return false, time.Minute, "rate_global"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.limits) > 50000 {
		for key, entry := range s.limits {
			if now.Sub(entry.start) >= s.opts.Window {
				delete(s.limits, key)
			}
		}
	}
	if len(s.strikes) > 50000 {
		for key, entry := range s.strikes {
			if now.Sub(entry.start) >= s.opts.Window && !now.Before(entry.bannedUntil) {
				delete(s.strikes, key)
			}
		}
	}
	if !onionOrI2P {
		strike := s.strikes[ip]
		if now.Before(strike.bannedUntil) {
			return false, time.Until(strike.bannedUntil), "banned"
		}
	}
	if !onionOrI2P {
		key := "ip:" + ip
		if s.opts.PerIP > 0 && !withinLimit(s.limits, key, s.opts.PerIP, now, s.opts.Window) {
			return false, rateRetry(s.limits[key], now, s.opts.Window), "rate_ip"
		}
	}
	emailKey := "email:" + strings.ToLower(strings.TrimSpace(email))
	if s.opts.PerEmail > 0 && !withinLimit(s.limits, emailKey, s.opts.PerEmail, now, s.opts.Window) {
		return false, rateRetry(s.limits[emailKey], now, s.opts.Window), "rate_email"
	}
	if s.opts.Global > 0 && !withinLimit(s.limits, "global", s.opts.Global, now, s.opts.Window) {
		return false, rateRetry(s.limits["global"], now, s.opts.Window), "rate_global"
	}
	return true, 0, ""
}

func (s *Service) CountAccepted(ip, email string, now time.Time, onionOrI2P bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !onionOrI2P && s.opts.PerIP > 0 {
		incrementLimit(s.limits, "ip:"+ip, now, s.opts.Window)
	}
	if s.opts.PerEmail > 0 {
		incrementLimit(s.limits, "email:"+strings.ToLower(strings.TrimSpace(email)), now, s.opts.Window)
	}
	if s.opts.Global > 0 {
		incrementLimit(s.limits, "global", now, s.opts.Window)
	}
}

func rateRetry(entry rateEntry, now time.Time, window time.Duration) time.Duration {
	remaining := window - now.Sub(entry.start)
	if remaining < time.Second {
		return time.Second
	}
	return remaining
}

func withinLimit(entries map[string]rateEntry, key string, max int, now time.Time, window time.Duration) bool {
	entry := entries[key]
	return entry.start.IsZero() || now.Sub(entry.start) >= window || entry.count < max
}

func incrementLimit(entries map[string]rateEntry, key string, now time.Time, window time.Duration) {
	entry := entries[key]
	if entry.start.IsZero() || now.Sub(entry.start) >= window {
		entry = rateEntry{start: now}
	}
	entry.count++
	entries[key] = entry
}

func (s *Service) IsDuplicate(values map[string]string, now time.Time) bool {
	key := normalizedFieldsHash(map[string]string{"email": values["email"], "subject": values["subject"], "message": values["message"]})
	s.mu.Lock()
	defer s.mu.Unlock()
	for old, expires := range s.duplicates {
		if !now.Before(expires) {
			delete(s.duplicates, old)
		}
	}
	_, found := s.duplicates[key]
	return found
}

func (s *Service) RememberSubmission(values map[string]string, now time.Time) {
	key := normalizedFieldsHash(map[string]string{"email": values["email"], "subject": values["subject"], "message": values["message"]})
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.duplicates) >= 10000 {
		for old, expires := range s.duplicates {
			if !now.Before(expires) {
				delete(s.duplicates, old)
			}
		}
		if len(s.duplicates) >= 10000 {
			for old := range s.duplicates {
				delete(s.duplicates, old)
				break
			}
		}
	}
	s.duplicates[key] = now.Add(s.opts.DuplicateWindow)
}

func (s *Service) SendContact(ctx context.Context, kind string, fields map[string]string) error {
	if !s.Enabled() || s.opts.Mailer == nil || s.opts.From == "" {
		return errors.New("contact delivery is not configured")
	}
	recipient := ""
	switch kind {
	case "abuse", "dmca":
		recipient = firstConfigured(s.opts.AbuseRecipient, s.opts.GeneralRecipient)
	case "privacy":
		recipient = firstConfigured(s.opts.DPORecipient, s.opts.GeneralRecipient)
	default:
		return errors.New("unsupported contact type")
	}
	if recipient == "" {
		return errors.New("contact recipient is not configured")
	}
	body := strings.Builder{}
	language := s.operatorLanguage()
	fmt.Fprintf(&body, "%s\n\n", s.translateFormat(language, "contact.email.operator_heading", map[string]string{"app_name": s.opts.AppName, "fqdn": s.opts.FQDN}))
	for _, key := range []string{"type", "name", "email", "reported_url", "reason", "copyrighted_work", "good_faith", "accuracy", "signature", "request_kind", "subject", "message"} {
		if value := strings.TrimSpace(fields[key]); value != "" {
			label := s.translate(language, "contact.email.field."+key)
			if key == "type" {
				value = s.translate(language, "contact.type."+value)
			}
			fmt.Fprintf(&body, "%s: %s\n", label, value)
		}
	}
	subject := s.translateFormat(language, "contact.email.operator_contact_subject", map[string]string{"app_name": s.opts.AppName, "subject": strings.TrimSpace(fields["subject"])})
	return s.opts.Mailer.Send(ctx, Email{From: s.opts.From, To: recipient, ReplyTo: fields["email"], Subject: subject, Body: body.String()})
}

func (s *Service) operatorLanguage() string {
	if language := i18n.Normalize(s.opts.DefaultLanguage); language != "" {
		return language
	}
	return "en"
}

func (s *Service) translate(language, key string) string {
	if s.opts.Translate != nil {
		return s.opts.Translate(language, key)
	}
	return i18n.Translate(language, key)
}

func (s *Service) translateFormat(language, key string, values map[string]string) string {
	message := s.translate(language, key)
	for name, value := range values {
		message = strings.ReplaceAll(message, "{"+name+"}", value)
	}
	return message
}

func firstConfigured(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func (s *Service) SecurityID(now time.Time) string {
	current, _, _ := s.currentInstallationSecrets(context.Background(), now)
	defer clear(current)
	window := now.UTC().Unix() / int64(securityIDWindow.Seconds())
	return securityIDFor(current, window)
}

func (s *Service) ValidateSecurityID(value string, now time.Time) (int64, bool) {
	if len(value) != 16 {
		return 0, false
	}
	if _, err := hex.DecodeString(value); err != nil {
		return 0, false
	}
	current := now.UTC().Unix() / int64(securityIDWindow.Seconds())
	currentSecret, previousSecret, until := s.currentInstallationSecrets(context.Background(), now)
	defer clear(currentSecret)
	defer clear(previousSecret)
	secrets := [][]byte{currentSecret}
	if len(previousSecret) == 32 && now.UTC().Before(until) {
		secrets = append(secrets, previousSecret)
	}
	for window := current; window >= current-1; window-- {
		for _, secret := range secrets {
			if subtle.ConstantTimeCompare([]byte(value), []byte(securityIDFor(secret, window))) == 1 {
				return window, true
			}
		}
	}
	return 0, false
}

func securityIDFor(secret []byte, window int64) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = fmt.Fprintf(mac, "%d", window)
	return hex.EncodeToString(mac.Sum(nil))[:16]
}

func (s *Service) FormToken(now time.Time) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	issued := now.UTC().Unix()
	nonceText := hex.EncodeToString(nonce[:])
	message := fmt.Sprintf("contact-form|%d|%s", issued, nonceText)
	current, _, _ := s.currentInstallationSecrets(context.Background(), now)
	defer clear(current)
	return fmt.Sprintf("%d.%s.%s", issued, nonceText, signWithSecret(current, message)), nil
}

func (s *Service) ConsumeFormToken(value string, now time.Time) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 3 {
		return false
	}
	issued, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || len(parts[1]) != 32 {
		return false
	}
	if _, err := hex.DecodeString(parts[1]); err != nil {
		return false
	}
	age := now.UTC().Unix() - issued
	if s.opts.MinFillSeconds > 0 && age < int64(s.opts.MinFillSeconds) || s.opts.MaxAgeSeconds > 0 && age > int64(s.opts.MaxAgeSeconds) {
		return false
	}
	message := fmt.Sprintf("contact-form|%d|%s", issued, parts[1])
	if !s.verifyInstallationSignature(parts[2], message, now) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireUsed(now)
	if _, exists := s.used["form:"+parts[1]]; exists {
		return false
	}
	if len(s.used) >= 50000 {
		return false
	}
	expires := time.Unix(1<<62, 0)
	if s.opts.MaxAgeSeconds > 0 {
		expires = time.Unix(issued, 0).Add(time.Duration(s.opts.MaxAgeSeconds) * time.Second)
	}
	s.used["form:"+parts[1]] = expires
	return true
}

func (s *Service) ReviewToken(fields map[string]string, flags string, now time.Time) (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	issued, nonceText := now.UTC().Unix(), hex.EncodeToString(nonce[:])
	fieldHash := normalizedFieldsHash(reviewFields(fields))
	message := fmt.Sprintf("contact-review|%d|%s|%s|%s", issued, nonceText, flags, fieldHash)
	current, _, _ := s.currentInstallationSecrets(context.Background(), now)
	defer clear(current)
	return fmt.Sprintf("%d.%s.%s.%s", issued, nonceText, flags, signWithSecret(current, message)), nil
}

func (s *Service) VerifyReviewToken(value string, fields map[string]string, now time.Time) bool {
	parts := strings.Split(value, ".")
	if len(parts) != 4 {
		return false
	}
	issued, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || len(parts[1]) != 32 {
		return false
	}
	age := now.UTC().Unix() - issued
	if s.opts.ReviewMinSeconds > 0 && age < int64(s.opts.ReviewMinSeconds) || s.opts.ReviewMaxSeconds > 0 && age > int64(s.opts.ReviewMaxSeconds) {
		return false
	}
	message := fmt.Sprintf("contact-review|%d|%s|%s|%s", issued, parts[1], parts[2], normalizedFieldsHash(reviewFields(fields)))
	if !s.verifyInstallationSignature(parts[3], message, now) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireUsed(now)
	if _, exists := s.used["review:"+parts[1]]; exists {
		return false
	}
	if len(s.used) >= 50000 {
		return false
	}
	expires := time.Unix(1<<62, 0)
	if s.opts.ReviewMaxSeconds > 0 {
		expires = time.Unix(issued, 0).Add(time.Duration(s.opts.ReviewMaxSeconds) * time.Second)
	}
	s.used["review:"+parts[1]] = expires
	return true
}

func (s *Service) verifyInstallationSignature(signature, message string, now time.Time) bool {
	current, previous, until := s.currentInstallationSecrets(context.Background(), now)
	defer clear(current)
	defer clear(previous)
	if constantHexEqual(signature, signWithSecret(current, message)) {
		return true
	}
	return len(previous) == 32 && now.UTC().Before(until) && constantHexEqual(signature, signWithSecret(previous, message))
}

func (s *Service) currentInstallationSecrets(ctx context.Context, now time.Time) ([]byte, []byte, time.Time) {
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if current, err := s.store.Secret(ctx, "installation_secret"); err == nil && len(current) == 32 {
		clear(s.installationSecret)
		s.installationSecret = current
		if rotationStore, ok := s.store.(interface {
			PreviousSecret(context.Context, string) ([]byte, time.Time, error)
		}); ok {
			if previous, until, previousErr := rotationStore.PreviousSecret(ctx, "installation_secret"); previousErr == nil {
				clear(s.previousSecret)
				s.previousSecret, s.previousUntil = previous, until
			} else if errors.Is(previousErr, sql.ErrNoRows) {
				clear(s.previousSecret)
				s.previousSecret, s.previousUntil = nil, time.Time{}
			}
		} else {
			clear(s.previousSecret)
			s.previousSecret, s.previousUntil = nil, time.Time{}
		}
	}
	return append([]byte(nil), s.installationSecret...), append([]byte(nil), s.previousSecret...), s.previousUntil
}

func reviewFields(fields map[string]string) map[string]string {
	copy := make(map[string]string, len(fields))
	for key, value := range fields {
		switch key {
		case "step", "review_token", "confirmed":
			continue
		}
		copy[key] = value
	}
	return copy
}

func (s *Service) IssueChallenge(ctx context.Context, languages ...string) (Challenge, error) {
	var a, b int
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return Challenge{}, err
	}
	a = int(entropy[0])%20 + 1
	b = int(entropy[1])%20 + 1
	operator := "+"
	answer := a + b
	if entropy[2]&1 == 1 {
		operator = "-"
		if b > a {
			a, b = b, a
		}
		answer = a - b
	}
	lang := "en"
	if len(languages) != 0 && strings.TrimSpace(languages[0]) != "" {
		lang = languages[0]
	}
	if s.opts.Translate != nil {
		key := "contact.captcha.plus"
		if operator == "-" {
			key = "contact.captcha.minus"
		}
		operator = s.opts.Translate(lang, key)
	}
	var idBytes [16]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return Challenge{}, err
	}
	id := hex.EncodeToString(idBytes[:])
	answerHash := hash([]byte(strconv.Itoa(answer)))
	err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO captcha_challenges(id,answer_hash,expires_at) VALUES(?,?,?)`), id, answerHash, time.Now().UTC().Add(s.opts.ChallengeTTL).Format(time.RFC3339Nano))
		return err
	})
	return Challenge{ID: id, Question: fmt.Sprintf("%d %s %d = ?", a, operator, b)}, err
}

func (s *Service) VerifyChallenge(ctx context.Context, id, answer string) bool {
	read, err := s.store.Read(ctx)
	if err != nil {
		return false
	}
	var stored string
	var expires time.Time
	if err := read.QueryRowContext(ctx, s.mapObjectNames(`SELECT answer_hash,expires_at FROM captcha_challenges WHERE id=?`), id).Scan(&stored, &expires); err != nil {
		return false
	}
	if !time.Now().UTC().Before(expires) {
		_ = s.store.Write(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, s.mapObjectNames(`DELETE FROM captcha_challenges WHERE id=?`), id)
			return err
		})
		return false
	}
	provided := hash([]byte(strings.TrimSpace(answer)))
	valid := constantHexEqual(stored, provided)
	_ = s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.mapObjectNames(`DELETE FROM captcha_challenges WHERE id=?`), id)
		return err
	})
	return valid
}

// VerifyCaptcha accepts one proof only and rejects provider failures closed.
func (s *Service) VerifyCaptcha(ctx context.Context, id, answer, response, remoteIP string) (verified bool) {
	if s == nil {
		return false
	}
	if response == "" {
		return id != "" && answer != "" && s.VerifyChallenge(ctx, id, answer)
	}
	if s.opts.Captcha != CaptchaRecaptcha && s.opts.Captcha != CaptchaHcaptcha {
		return false
	}
	endpoint := "https://www.google.com/recaptcha/api/siteverify"
	if s.opts.Captcha == CaptchaHcaptcha {
		endpoint = "https://api.hcaptcha.com/siteverify"
	}
	if s.opts.CaptchaSecretKey == "" {
		return false
	}
	form := url.Values{"secret": {s.opts.CaptchaSecretKey}, "response": {response}}
	if s.opts.Captcha == CaptchaRecaptcha && remoteIP != "" {
		form.Set("remoteip", remoteIP)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return false
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	client := s.opts.CaptchaHTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	result, err := client.Do(request)
	if err != nil {
		return false
	}
	defer func() {
		if err := result.Body.Close(); err != nil {
			verified = false
		}
	}()
	if result.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(result.Body, 4096))
	if err != nil {
		return false
	}
	var verification struct {
		Success bool `json:"success"`
	}
	return json.Unmarshal(body, &verification) == nil && verification.Success
}

func (s *Service) StoreSecurityReport(ctx context.Context, report SecurityReport, idWindow int64, statusBases ...string) (SecuritySubmission, error) {
	releaseKeyLock, err := LockSecurityReportKeyRotation(s.opts.SecurityKeyLockPath)
	if err != nil {
		return SecuritySubmission{}, fmt.Errorf("lock project PGP key for report submission: %w", err)
	}
	defer releaseKeyLock()
	if !s.opts.Enabled {
		return SecuritySubmission{}, errors.New("contact reporting is disabled")
	}
	if s.opts.SecurityRecipient == "" {
		return SecuritySubmission{}, errors.New("security report delivery is not configured")
	}
	trackingBytes := make([]byte, 8)
	if _, err := rand.Read(trackingBytes); err != nil {
		return SecuritySubmission{}, err
	}
	trackingID := "sec_" + hex.EncodeToString(trackingBytes)
	statusTokenBytes := make([]byte, 32)
	if _, err := rand.Read(statusTokenBytes); err != nil {
		return SecuritySubmission{}, err
	}
	statusToken := base64.RawURLEncoding.EncodeToString(statusTokenBytes)
	statusBase := s.opts.ReportURL
	if len(statusBases) != 0 && strings.TrimSpace(statusBases[0]) != "" {
		statusBase = statusBases[0]
	}
	statusURL := strings.TrimRight(statusBase, "/") + "/server/security/report/" + trackingID + "?token=" + statusToken
	body, err := json.Marshal(report)
	if err != nil {
		return SecuritySubmission{}, err
	}
	contact, err := json.Marshal(map[string]string{"email": report.Email, "researcher_gpg": report.ResearcherGPG})
	if err != nil {
		return SecuritySubmission{}, err
	}
	bodyEncrypted, err := s.encrypt(body)
	if err != nil {
		return SecuritySubmission{}, err
	}
	contactEncrypted, err := s.encrypt(contact)
	if err != nil {
		return SecuritySubmission{}, err
	}
	alg := "aes-256-gcm"
	if s.opts.ProjectPGP != nil {
		bodyEncrypted, err = s.opts.ProjectPGP.Encrypt(ctx, body, s.opts.SecurityRecipient)
		if err != nil {
			return SecuritySubmission{}, fmt.Errorf("encrypt security report: %w", err)
		}
		alg = "pgp"
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, s.mapObjectNames(`INSERT INTO security_reports(tracking_id,id_window,severity,component,body_enc,body_alg,contact_enc,credit_pref,credit_name,cve_requested,token_hash) VALUES(?,?,?,?,?,?,?,?,?,?,?)`), trackingID, idWindow, strings.ToLower(report.Severity), report.Component, bodyEncrypted, alg, contactEncrypted, report.CreditPreference, nullableCredit(report), report.CVERequested, hash([]byte(statusToken)))
		return err
	}); err != nil {
		return SecuritySubmission{}, err
	}
	releaseKeyLock()
	attachment := append([]byte(nil), bodyEncrypted...)
	operatorLanguage := s.operatorLanguage()
	maintainerNotice := s.translateFormat(operatorLanguage, "contact.email.security_operator_body_server_encrypted", map[string]string{"app_name": s.opts.AppName, "fqdn": s.opts.FQDN})
	attachmentType := "application/octet-stream"
	if s.opts.ProjectPGP == nil {
		maintainerNotice = s.translateFormat(operatorLanguage, "contact.email.security_operator_body_no_pgp", map[string]string{"app_name": s.opts.AppName, "fqdn": s.opts.FQDN})
	} else {
		attachmentType = "application/pgp-encrypted"
	}
	notified := false
	if s.opts.Mailer != nil && s.opts.From != "" {
		operatorSubject := s.translateFormat(operatorLanguage, "contact.email.security_operator_subject", map[string]string{"app_name": s.opts.AppName, "tracking_id": trackingID})
		notified = s.opts.Mailer.Send(ctx, Email{From: s.opts.From, To: s.opts.SecurityRecipient, Subject: operatorSubject, Body: maintainerNotice, Attachment: attachment, ContentType: attachmentType}) == nil
	}
	ackLanguage := report.Language
	if i18n.Normalize(ackLanguage) == "" {
		ackLanguage = s.operatorLanguage()
	}
	ack := Email{From: s.opts.From, To: report.Email, Subject: s.translate(ackLanguage, "contact.email.security_ack_subject"), Body: s.translateFormat(ackLanguage, "contact.email.security_ack_body", map[string]string{"app_name": s.opts.AppName, "fqdn": s.opts.FQDN, "tracking_id": trackingID, "status_url": statusURL})}
	canAck := true
	if s.opts.ResearcherPGP != nil && report.ResearcherGPG != "" {
		ackBody, encryptErr := s.opts.ResearcherPGP.Encrypt(ctx, []byte(ack.Body), report.ResearcherGPG)
		if encryptErr == nil {
			ack.Body = ""
			ack.Attachment = ackBody
			ack.ContentType = "application/pgp-encrypted"
		} else {
			canAck = false
		}
	} else if report.ResearcherGPG != "" {
		canAck = false
	}
	ackSent := false
	if canAck && s.opts.Mailer != nil && s.opts.From != "" {
		if err := s.opts.Mailer.Send(ctx, ack); err == nil {
			ackSent = true
		}
	}
	return SecuritySubmission{TrackingID: trackingID, StatusURL: statusURL, AckSent: ackSent, Notified: notified}, nil
}

func (s *Service) ReadSecurityStatus(ctx context.Context, trackingID, token string, now time.Time) (SecurityStatus, error) {
	if !strings.HasPrefix(trackingID, "sec_") || len(trackingID) != 20 || len(token) < 32 {
		return SecurityStatus{}, errors.New("report not found")
	}
	read, err := s.store.Read(ctx)
	if err != nil {
		return SecurityStatus{}, errors.New("report not found")
	}
	var storedHash, status, comment, disclosure string
	var closed sql.NullTime
	var lastUsed sql.NullString
	if err := read.QueryRowContext(ctx, s.mapObjectNames(`SELECT token_hash,status,researcher_comment,COALESCE(disclosure_date,''),closed_at,token_last_used FROM security_reports WHERE tracking_id=?`), trackingID).Scan(&storedHash, &status, &comment, &disclosure, &closed, &lastUsed); err != nil {
		return SecurityStatus{}, errors.New("report not found")
	}
	if !constantHexEqual(storedHash, hash([]byte(token))) {
		return SecurityStatus{}, errors.New("report not found")
	}
	today := now.UTC().Format("2006-01-02")
	if lastUsed.Valid && lastUsed.String == today {
		return SecurityStatus{}, errors.New("report not found")
	}
	if closed.Valid && now.UTC().After(closed.Time.UTC().Add(30*24*time.Hour)) {
		return SecurityStatus{}, errors.New("report not found")
	}
	if err := s.store.Write(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, s.mapObjectNames(`UPDATE security_reports SET token_last_used=? WHERE tracking_id=? AND token_hash=? AND (token_last_used IS NULL OR token_last_used<>?)`), today, trackingID, storedHash, today)
		if err != nil {
			return err
		}
		affected, err := result.RowsAffected()
		if err != nil || affected != 1 {
			return errors.New("report not found")
		}
		return nil
	}); err != nil {
		return SecurityStatus{}, errors.New("report not found")
	}
	return SecurityStatus{Status: status, Comment: comment, DisclosureDate: disclosure}, nil
}

func (s *Service) ListThanks(ctx context.Context) (entries []ThanksEntry, resultErr error) {
	read, err := s.store.Read(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := read.QueryContext(ctx, s.mapObjectNames(`SELECT credit,disclosed_on,severity FROM security_thanks ORDER BY disclosed_on DESC,tracking_id DESC`))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := rows.Close(); err != nil && resultErr == nil {
			resultErr = err
		}
	}()
	entries = make([]ThanksEntry, 0)
	for rows.Next() {
		var entry ThanksEntry
		if err := rows.Scan(&entry.Credit, &entry.Date, &entry.Severity); err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	return entries, rows.Err()
}

func nullableCredit(report SecurityReport) interface{} {
	switch report.CreditPreference {
	case "name":
		return report.Name
	case "handle":
		return report.CreditHandle
	case "anon", "no":
		return nil
	default:
		return nil
	}
}

func (s *Service) encrypt(plain []byte) ([]byte, error) {
	key := s.currentEncryptionKey()
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return aead.Seal(nonce, nonce, plain, nil), nil
}

// SecurityReportRecipient decrypts only the researcher's email address for a status notice.
func SecurityReportRecipient(ctx context.Context, store Store, trackingID string, encryptionKey []byte) (string, error) {
	if current, err := config.ReadEncryptionKey(config.SecretsFilePath()); err == nil {
		encryptionKey = current
		defer clear(current)
	}
	if store == nil || len(encryptionKey) != 32 {
		return "", errors.New("security report contact is unavailable")
	}
	read, err := store.Read(ctx)
	if err != nil {
		return "", fmt.Errorf("read security report contact: %w", err)
	}
	var ciphertext []byte
	query := `SELECT contact_enc FROM security_reports WHERE tracking_id=?`
	if mapper, ok := store.(interface{ MapObjectNames(string) string }); ok {
		query = mapper.MapObjectNames(query)
	}
	if err := read.QueryRowContext(ctx, query, trackingID).Scan(&ciphertext); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("read security report contact: %w", err)
	}
	if len(ciphertext) == 0 {
		return "", nil
	}
	block, err := aes.NewCipher(encryptionKey)
	if err != nil {
		return "", errors.New("decrypt security report contact")
	}
	aead, err := cipher.NewGCM(block)
	if err != nil || len(ciphertext) < aead.NonceSize() {
		return "", errors.New("decrypt security report contact")
	}
	nonce, sealed := ciphertext[:aead.NonceSize()], ciphertext[aead.NonceSize():]
	plain, err := aead.Open(nil, nonce, sealed, nil)
	if err != nil {
		rotationStore, ok := store.(interface {
			PreviousSecretValue(context.Context, string) (string, time.Time, error)
		})
		if !ok {
			return "", errors.New("decrypt security report contact")
		}
		wrapped, until, previousErr := rotationStore.PreviousSecretValue(ctx, "encryption_key")
		if previousErr != nil || wrapped == "" || !time.Now().UTC().Before(until) {
			return "", errors.New("decrypt security report contact")
		}
		oldText, decryptErr := config.DecryptSecretValue(wrapped, encryptionKey)
		if decryptErr != nil {
			return "", errors.New("decrypt security report contact")
		}
		oldKey, decodeErr := base64.StdEncoding.DecodeString(oldText)
		if decodeErr != nil || len(oldKey) != 32 {
			return "", errors.New("decrypt security report contact")
		}
		oldBlock, blockErr := aes.NewCipher(oldKey)
		clear(oldKey)
		if blockErr != nil {
			return "", errors.New("decrypt security report contact")
		}
		oldAEAD, aeadErr := cipher.NewGCM(oldBlock)
		if aeadErr != nil {
			return "", errors.New("decrypt security report contact")
		}
		plain, err = oldAEAD.Open(nil, nonce, sealed, nil)
		if err != nil {
			return "", errors.New("decrypt security report contact")
		}
		newBlock, blockErr := aes.NewCipher(encryptionKey)
		if blockErr != nil {
			clear(plain)
			return "", errors.New("encrypt security report contact")
		}
		newAEAD, aeadErr := cipher.NewGCM(newBlock)
		if aeadErr != nil {
			clear(plain)
			return "", errors.New("encrypt security report contact")
		}
		newNonce := make([]byte, newAEAD.NonceSize())
		if _, err := rand.Read(newNonce); err != nil {
			clear(plain)
			return "", err
		}
		rotated := newAEAD.Seal(newNonce, newNonce, plain, nil)
		clear(plain)
		if err := store.Write(ctx, func(tx *sql.Tx) error {
			query := `UPDATE security_reports SET contact_enc=? WHERE tracking_id=? AND contact_enc=?`
			if mapper, ok := store.(interface{ MapObjectNames(string) string }); ok {
				query = mapper.MapObjectNames(query)
			}
			_, err := tx.ExecContext(ctx, query, rotated, trackingID, ciphertext)
			return err
		}); err != nil {
			return "", err
		}
		plain, err = newAEAD.Open(nil, newNonce, rotated[newAEAD.NonceSize():], nil)
		if err != nil {
			return "", errors.New("decrypt rotated security report contact")
		}
	}
	var contact struct {
		Email string `json:"email"`
	}
	if err := json.Unmarshal(plain, &contact); err != nil {
		return "", errors.New("decode security report contact")
	}
	defer clear(plain)
	return strings.TrimSpace(contact.Email), nil
}

func (s *Service) currentEncryptionKey() []byte {
	if key, err := config.ReadEncryptionKey(config.SecretsFilePath()); err == nil {
		return key
	}
	return append([]byte(nil), s.opts.EncryptionKey...)
}

func signWithSecret(key []byte, text string) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(text))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) expireUsed(now time.Time) {
	for nonce, expiry := range s.used {
		if !now.Before(expiry) {
			delete(s.used, nonce)
		}
	}
}

func normalizedFieldsHash(fields map[string]string) string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, key := range keys {
		_, _ = fmt.Fprintf(h, "%s\x00%s\x00", key, strings.Join(strings.Fields(strings.ToLower(strings.TrimSpace(fields[key]))), " "))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func hash(value []byte) string { sum := sha256.Sum256(value); return hex.EncodeToString(sum[:]) }

func constantHexEqual(a, b string) bool {
	left, err1 := hex.DecodeString(a)
	right, err2 := hex.DecodeString(b)
	if err1 != nil || err2 != nil || len(left) != len(right) {
		return false
	}
	return subtle.ConstantTimeCompare(left, right) == 1
}
