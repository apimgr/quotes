package contact

import (
	"context"
	"database/sql"
	"encoding/base64"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/database"
)

type testMailer struct {
	messages []Email
	err      error
}

func (m *testMailer) Send(_ context.Context, message Email) error {
	m.messages = append(m.messages, message)
	return m.err
}

func newTestService(t *testing.T, options Options) (*Service, *database.Store) {
	t.Helper()
	store, err := database.OpenSQLite(filepath.Join(t.TempDir(), "server.db"), database.Pool{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	key, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	options.EncryptionKey = key
	service, err := New(context.Background(), store, options)
	if err != nil {
		t.Fatal(err)
	}
	return service, store
}

func TestNewValidatesStoreAndEncryptionKey(t *testing.T) {
	if _, err := New(context.Background(), nil, Options{}); err == nil {
		t.Fatal("New accepted a nil store")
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
	if _, err := New(context.Background(), store, Options{}); err == nil || !strings.Contains(err.Error(), "32 bytes") {
		t.Fatalf("New with an invalid key returned %v", err)
	}
	if !DefaultOptions().Enabled {
		t.Fatal("default contact reporting is not enabled")
	}
}

func TestSecurityIDAndFormTokenValidation(t *testing.T) {
	service, _ := newTestService(t, DefaultOptions())
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	current := service.SecurityID(now)
	if window, ok := service.ValidateSecurityID(current, now); !ok || window != now.Unix()/int64(securityIDWindow.Seconds()) {
		t.Fatalf("current security ID rejected: window=%d ok=%t", window, ok)
	}
	if _, ok := service.ValidateSecurityID("not-a-security-id", now); ok {
		t.Fatal("malformed security ID accepted")
	}
	oldID := securityIDFor(service.installationSecret, now.Unix()/int64(securityIDWindow.Seconds())-1)
	if _, ok := service.ValidateSecurityID(oldID, now); !ok {
		t.Fatal("previous security ID window rejected")
	}
	form, err := service.FormToken(now)
	if err != nil {
		t.Fatal(err)
	}
	if service.ConsumeFormToken(form, now.Add(2*time.Second)) {
		t.Fatal("form token bypassed the minimum-fill delay")
	}
	if !service.ConsumeFormToken(form, now.Add(4*time.Second)) {
		t.Fatal("valid form token rejected")
	}
	if service.ConsumeFormToken(form, now.Add(5*time.Second)) {
		t.Fatal("form token replay accepted")
	}
	second, err := service.FormToken(now)
	if err != nil {
		t.Fatal(err)
	}
	if service.ConsumeFormToken(second+"x", now.Add(4*time.Second)) || service.ConsumeFormToken(second, now.Add(13*time.Hour)) {
		t.Fatal("tampered or expired form token accepted")
	}
}

func TestSecurityIDUsesRotatedSecretAndAcceptsPreviousDuringGrace(t *testing.T) {
	service, store := newTestService(t, DefaultOptions())
	ctx := context.Background()
	oldSecret, err := store.Secret(ctx, "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	defer clear(oldSecret)
	now := time.Now().UTC()
	oldID := service.SecurityID(now)
	nextSecret := make([]byte, 32)
	for index := range nextSecret {
		nextSecret[index] = byte(index + 50)
	}
	nowText := now.Format(time.RFC3339Nano)
	until := now.Add(7 * 24 * time.Hour).Format(time.RFC3339Nano)
	if err := store.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('installation_secret_previous',?,?)`, base64.StdEncoding.EncodeToString(oldSecret), nowText); err != nil {
			return err
		}
		if _, err := tx.Exec(`INSERT INTO app_secrets(name,value,updated_at) VALUES('installation_secret_previous_until',?,?)`, until, nowText); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE app_secrets SET value=?,updated_at=? WHERE name='installation_secret'`, base64.StdEncoding.EncodeToString(nextSecret), nowText)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	newID := service.SecurityID(now)
	if newID == oldID {
		t.Fatal("new security IDs still use the previous installation secret")
	}
	if _, ok := service.ValidateSecurityID(oldID, now); !ok {
		t.Fatal("previous security ID was rejected during grace")
	}
}

func TestReviewTokenBindsFieldsAndAllowsSingleUse(t *testing.T) {
	service, _ := newTestService(t, DefaultOptions())
	now := time.Now().UTC()
	fields := map[string]string{"email": "User@Example.test", "message": "  Report   body ", "review_token": "ignored"}
	token, err := service.ReviewToken(fields, "clean", now)
	if err != nil {
		t.Fatal(err)
	}
	fields["step"] = "review"
	if !service.VerifyReviewToken(token, fields, now.Add(3*time.Second)) {
		t.Fatal("valid review token rejected after review delay")
	}
	if service.VerifyReviewToken(token, fields, now.Add(4*time.Second)) {
		t.Fatal("review token replay accepted")
	}
	changed, err := service.ReviewToken(fields, "clean", now)
	if err != nil {
		t.Fatal(err)
	}
	fields["message"] = "different report"
	if service.VerifyReviewToken(changed, fields, now.Add(3*time.Second)) {
		t.Fatal("review token accepted modified content")
	}
}

func TestRateLimitsStrikesDuplicatesAndOnionExemption(t *testing.T) {
	options := DefaultOptions()
	options.PerIP, options.PerEmail, options.Global, options.Strikes = 1, 2, 3, 2
	service, _ := newTestService(t, options)
	now := time.Now().UTC()
	if allowed, _, _ := service.CheckRate("192.0.2.1", "a@example.test", now, false); !allowed {
		t.Fatal("first request was blocked")
	}
	service.CountAccepted("192.0.2.1", "a@example.test", now, false)
	if allowed, retry, reason := service.CheckRate("192.0.2.1", "a@example.test", now, false); allowed || retry <= 0 || reason != "rate_ip" {
		t.Fatalf("per-IP limit result = %t, %s, %q", allowed, retry, reason)
	}
	if allowed, _, _ := service.CheckRate("192.0.2.1", "a@example.test", now, true); !allowed {
		t.Fatal("onion/I2P request was blocked by the per-IP limit")
	}
	service.SpamBlocked("192.0.2.2", "invalid", now, false)
	service.SpamBlocked("192.0.2.2", "invalid", now.Add(time.Second), false)
	if allowed, _, reason := service.CheckRate("192.0.2.2", "b@example.test", now.Add(2*time.Second), false); allowed || reason != "banned" {
		t.Fatalf("struck IP result = %t, %q", allowed, reason)
	}
	values := map[string]string{"email": " A@Example.test ", "subject": "Same subject", "message": "some   text"}
	if service.IsDuplicate(values, now) {
		t.Fatal("unseen report marked duplicate")
	}
	service.RememberSubmission(values, now)
	values["email"], values["message"] = "a@example.test", "some text"
	if !service.IsDuplicate(values, now.Add(time.Second)) {
		t.Fatal("normalized duplicate was not detected")
	}
	if service.IsDuplicate(values, now.Add(25*time.Hour)) {
		t.Fatal("expired duplicate remained active")
	}
}

func TestSendContactUsesConfiguredFallbackAndRejectsUnknownKinds(t *testing.T) {
	mailer := &testMailer{}
	options := DefaultOptions()
	options.AppName = "Quotes API"
	options.FQDN = "quotes.example.test"
	options.From, options.GeneralRecipient, options.Mailer = "Quotes <noreply@example.test>", "general@example.test", mailer
	service, _ := newTestService(t, options)
	fields := map[string]string{"email": "reporter@example.test", "subject": "A report", "message": "Details", "type": "abuse"}
	if err := service.SendContact(context.Background(), "abuse", fields); err != nil {
		t.Fatal(err)
	}
	if len(mailer.messages) != 1 || mailer.messages[0].To != "general@example.test" || mailer.messages[0].ReplyTo != fields["email"] {
		t.Fatalf("contact message = %#v", mailer.messages)
	}
	wantSubject := i18n.Format("en", "contact.email.operator_contact_subject", map[string]string{"app_name": "Quotes API", "subject": "A report"})
	if mailer.messages[0].Subject != wantSubject {
		t.Fatalf("contact subject = %q", mailer.messages[0].Subject)
	}
	wantMessageLabel := i18n.Translate("en", "contact.email.field.message")
	if !strings.Contains(mailer.messages[0].Body, wantMessageLabel+": Details") || strings.Contains(mailer.messages[0].Body, "website:") {
		t.Fatalf("contact message body = %q", mailer.messages[0].Body)
	}
	if err := service.SendContact(context.Background(), "unknown", fields); err == nil {
		t.Fatal("unsupported contact type accepted")
	}
}

func TestIssueAndVerifyChallengeIsSingleUse(t *testing.T) {
	service, _ := newTestService(t, DefaultOptions())
	service.opts.Translate = func(language, key string) string {
		if language != "fr" || !strings.HasPrefix(key, "contact.captcha.") {
			t.Fatalf("translation arguments = %q, %q", language, key)
		}
		if strings.HasSuffix(key, "minus") {
			return "moins"
		}
		return "plus"
	}
	challenge, err := service.IssueChallenge(context.Background(), "fr")
	if err != nil {
		t.Fatal(err)
	}
	match := regexp.MustCompile(`^(\d+) (plus|moins) (\d+) = \?$`).FindStringSubmatch(challenge.Question)
	if len(match) != 4 {
		t.Fatalf("challenge question has unexpected format: %q", challenge.Question)
	}
	a, _ := strconv.Atoi(match[1])
	b, _ := strconv.Atoi(match[3])
	answer := a + b
	if match[2] == "moins" {
		answer = a - b
	}
	if !service.VerifyChallenge(context.Background(), challenge.ID, strconv.Itoa(answer)) {
		t.Fatal("correct challenge answer rejected")
	}
	if service.VerifyChallenge(context.Background(), challenge.ID, strconv.Itoa(answer)) {
		t.Fatal("challenge replay accepted")
	}
	if service.VerifyCaptcha(context.Background(), "", "", "", "") {
		t.Fatal("empty CAPTCHA accepted")
	}
}

func TestSecurityReportIsEncryptedAndStatusTokenIsRateLimited(t *testing.T) {
	mailer := &testMailer{}
	options := DefaultOptions()
	options.From = "Quotes <noreply@example.test>"
	options.SecurityRecipient = "security@example.test"
	options.Mailer = mailer
	service, store := newTestService(t, options)
	report := SecurityReport{Email: "researcher@example.test", Severity: "High", Component: "API", Summary: "Sensitive finding", Timestamp: time.Now().UTC()}
	submission, err := service.StoreSecurityReport(context.Background(), report, time.Now().Unix()/int64(securityIDWindow.Seconds()), "https://quotes.example.test")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(submission.TrackingID, "sec_") || !submission.AckSent || len(mailer.messages) != 2 {
		t.Fatalf("submission = %#v, sent messages = %d", submission, len(mailer.messages))
	}
	encryptionKey, err := store.Secret(context.Background(), "installation_secret")
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := SecurityReportRecipient(context.Background(), store, submission.TrackingID, encryptionKey)
	if err != nil || recipient != report.Email {
		t.Fatalf("decrypted security report recipient = %q, %v", recipient, err)
	}
	parsed, err := url.Parse(submission.StatusURL)
	if err != nil {
		t.Fatal(err)
	}
	token := parsed.Query().Get("token")
	status, err := service.ReadSecurityStatus(context.Background(), submission.TrackingID, token, time.Now().UTC())
	if err != nil || status.Status != "received" {
		t.Fatalf("security status = %#v, %v", status, err)
	}
	if _, err := service.ReadSecurityStatus(context.Background(), submission.TrackingID, token, time.Now().UTC()); err == nil {
		t.Fatal("same-day report status token replay accepted")
	}
	read, err := store.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var encrypted []byte
	if err := read.QueryRow(`SELECT body_enc FROM security_reports WHERE tracking_id=?`, submission.TrackingID).Scan(&encrypted); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encrypted), report.Summary) {
		t.Fatal("security report body was stored as plaintext")
	}
	if _, err := service.ReadSecurityStatus(context.Background(), submission.TrackingID, "wrong-token-that-is-long-enough-to-test", time.Now().Add(24*time.Hour)); err == nil {
		t.Fatal("invalid status token accepted")
	}
}

func TestSecurityEmailLanguagesSeparateSubmitterFromOperator(t *testing.T) {
	mailer := &testMailer{}
	options := DefaultOptions()
	options.AppName = "Quotes"
	options.FQDN = "quotes.example.test"
	options.DefaultLanguage = "de"
	options.From = "Quotes <noreply@example.test>"
	options.SecurityRecipient = "security@example.test"
	options.Mailer = mailer
	options.Translate = func(language, key string) string { return language + ":" + key }
	service, _ := newTestService(t, options)
	report := SecurityReport{Email: "researcher@example.test", Severity: "High", Component: "API", Summary: "Sensitive finding", Timestamp: time.Now().UTC(), Language: "fr"}
	if _, err := service.StoreSecurityReport(context.Background(), report, time.Now().Unix()/int64(securityIDWindow.Seconds()), "https://quotes.example.test"); err != nil {
		t.Fatal(err)
	}
	if len(mailer.messages) != 2 {
		t.Fatalf("sent messages = %d, want operator notice and submitter acknowledgement", len(mailer.messages))
	}
	if !strings.HasPrefix(mailer.messages[0].Subject, "de:") || !strings.Contains(mailer.messages[0].Body, "de:") {
		t.Fatalf("operator notice did not use default language: %#v", mailer.messages[0])
	}
	if !strings.HasPrefix(mailer.messages[1].Subject, "fr:") || !strings.Contains(mailer.messages[1].Body, "fr:") {
		t.Fatalf("submitter acknowledgement did not use request language: %#v", mailer.messages[1])
	}
}

func TestListThanksReturnsOrderedEntries(t *testing.T) {
	service, store := newTestService(t, DefaultOptions())
	if _, err := service.ListThanks(context.Background()); err != nil {
		t.Fatal(err)
	}
	err := store.Write(context.Background(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO security_thanks(tracking_id,credit,disclosed_on,severity) VALUES('sec_0000000000000001','Alice','2026-01-01','low'),('sec_0000000000000002','Bob','2026-02-01','high')`)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	entries, err := service.ListThanks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Credit != "Bob" || entries[1].Credit != "Alice" {
		t.Fatalf("thanks entries = %#v", entries)
	}
}

func TestSecurityReportRequiresConfiguredDelivery(t *testing.T) {
	options := DefaultOptions()
	service, _ := newTestService(t, options)
	_, err := service.StoreSecurityReport(context.Background(), SecurityReport{}, 1)
	if err == nil || !strings.Contains(err.Error(), "delivery is not configured") {
		t.Fatalf("unconfigured security report error = %v", err)
	}
}
