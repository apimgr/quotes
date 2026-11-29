package notification

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"net/http"
	"net/http/httptest"

	"github.com/apimgr/quotes/src/common/i18n"
)

func TestSMTPTLSModesAndPrivateIPVerification(t *testing.T) {
	for _, address := range []string{"10.0.0.1", "172.16.0.1", "172.31.255.254", "192.168.0.1", "100.64.0.1", "127.0.0.1", "169.254.1.1", "::1", "fc00::1", "fe80::1"} {
		if !tlsConfiguration(address).InsecureSkipVerify {
			t.Errorf("private IP %s must skip certificate verification", address)
		}
	}
	for _, address := range []string{"8.8.8.8", "example.test"} {
		if tlsConfiguration(address).InsecureSkipVerify {
			t.Errorf("public or hostname %s must verify certificates", address)
		}
	}
	if !usesImplicitTLS(SMTPConfig{TLS: "tls"}, 25) {
		t.Fatal("explicit tls mode must use implicit TLS")
	}
	if !usesImplicitTLS(SMTPConfig{TLS: "auto"}, 465) {
		t.Fatal("auto on port 465 must use implicit TLS")
	}
	for _, port := range []int{25, 587, 2525} {
		if usesImplicitTLS(SMTPConfig{TLS: "auto"}, port) {
			t.Errorf("auto on port %d must not begin with a TLS handshake", port)
		}
	}
}
func TestSMTPAutoAndSTARTTLSHandshake(t *testing.T) {
	t.Run("plain port stays plaintext without STARTTLS", func(t *testing.T) {
		server := newSMTPTestServer(t, false, false)
		connection, client, secure, err := openSMTPAt(context.Background(), smtpTestConfig(), SMTPConfig{Host: "127.0.0.1", Port: "25", TLS: "auto"}, server.address, 25)
		if err != nil {
			t.Fatal(err)
		}
		if secure {
			t.Fatal("plain port unexpectedly negotiated TLS")
		}
		_ = client.Quit()
		_ = connection.Close()
		if server.tlsSeen.Load() {
			t.Fatal("plain SMTP sent a TLS hello before EHLO")
		}
	})
	t.Run("auto uses STARTTLS when offered", func(t *testing.T) {
		server := newSMTPTestServer(t, true, false)
		connection, client, secure, err := openSMTPAt(context.Background(), smtpTestConfig(), SMTPConfig{Host: "127.0.0.1", Port: "587", TLS: "auto"}, server.address, 587)
		if err != nil {
			t.Fatal(err)
		}
		if !secure || !server.tlsSeen.Load() {
			t.Fatal("auto did not upgrade the SMTP connection")
		}
		_ = client.Quit()
		_ = connection.Close()
	})
	t.Run("required STARTTLS fails closed", func(t *testing.T) {
		server := newSMTPTestServer(t, false, false)
		_, _, _, err := openSMTPAt(context.Background(), smtpTestConfig(), SMTPConfig{Host: "127.0.0.1", Port: "587", TLS: "starttls"}, server.address, 587)
		if err == nil || !strings.Contains(err.Error(), "does not offer required STARTTLS") {
			t.Fatalf("expected required STARTTLS failure, got %v", err)
		}
	})
	t.Run("credentials cannot use plaintext", func(t *testing.T) {
		server := newSMTPTestServer(t, false, false)
		_, _, _, err := openSMTPAt(context.Background(), smtpTestConfig(), SMTPConfig{Host: "127.0.0.1", Port: "25", TLS: "auto", Username: "user", Password: "secret"}, server.address, 25)
		if err == nil || !strings.Contains(err.Error(), "credentials require a TLS") {
			t.Fatalf("expected plaintext auth rejection, got %v", err)
		}
	})
	t.Run("implicit TLS starts TLS before SMTP", func(t *testing.T) {
		server := newSMTPTestServer(t, false, true)
		connection, client, secure, err := openSMTPAt(context.Background(), smtpTestConfig(), SMTPConfig{Host: "127.0.0.1", Port: "465", TLS: "auto"}, server.address, 465)
		if err != nil {
			t.Fatal(err)
		}
		if !secure || !server.tlsSeen.Load() {
			t.Fatal("implicit TLS was not negotiated before SMTP")
		}
		_ = client.Quit()
		_ = connection.Close()
	})
}

func TestBuildMessageHeadersEncodingAndMIME(t *testing.T) {
	cfg := smtpTestConfig()
	cfg.FromName = "Quotes – Notifications"
	cfg.FromEmail = "notifications@example.test"
	cfg.ReplyTo = "reply@example.test"
	cfg.FQDN = "quotes.example.test"
	message := Message{To: "person@example.test", Subject: "Café status", Plain: "A plain message\nSecond line", HTML: "<p>A message</p>"}
	built, err := buildMessage(cfg, message)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(built.data))
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Header.Get("MIME-Version") != "1.0" || parsed.Header.Get("Auto-Submitted") != "auto-generated" || parsed.Header.Get("Date") == "" || !strings.HasPrefix(parsed.Header.Get("Message-ID"), "<") || parsed.Header.Get("Reply-To") != "reply@example.test" {
		t.Fatalf("required headers missing: %#v", parsed.Header)
	}
	decoder := new(mime.WordDecoder)
	from, err := decoder.DecodeHeader(parsed.Header.Get("From"))
	if err != nil || !strings.Contains(from, "Quotes – Notifications") {
		t.Fatalf("From display name did not round trip: %q, %v", from, err)
	}
	subject, err := decoder.DecodeHeader(parsed.Header.Get("Subject"))
	if err != nil || subject != "Café status" {
		t.Fatalf("subject did not round trip: %q, %v", subject, err)
	}
	mediaType, parameters, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/alternative" {
		t.Fatalf("invalid multipart header: %s, %v", mediaType, err)
	}
	reader := multipart.NewReader(parsed.Body, parameters["boundary"])
	first, err := reader.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if first.Header.Get("Content-Type") != "text/plain; charset=UTF-8" {
		t.Fatalf("plain part was not first: %s", first.Header.Get("Content-Type"))
	}
	plain, err := io.ReadAll(quotedprintable.NewReader(first))
	if err != nil || strings.TrimSpace(string(plain)) == "" || !strings.Contains(string(plain), "A plain message") {
		t.Fatalf("plain text was empty or malformed: %q, %v", plain, err)
	}
	second, err := reader.NextPart()
	if err != nil {
		t.Fatal(err)
	}
	if second.Header.Get("Content-Type") != "text/html; charset=UTF-8" {
		t.Fatalf("HTML part missing: %s", second.Header.Get("Content-Type"))
	}
	if _, err := io.ReadAll(quotedprintable.NewReader(second)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(built.data), "\r\n") {
		t.Fatal("message did not use CRLF line endings")
	}
	if err := validateLineLengths(built.data); err != nil {
		t.Fatal(err)
	}
}

func TestBuildTextOnlyMessageOmitsHTMLAlternative(t *testing.T) {
	built, err := buildMessage(smtpTestConfig(), Message{To: "person@example.test", Subject: "Report", Plain: "A plain report", TextOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mail.ReadMessage(bytes.NewReader(built.data))
	if err != nil {
		t.Fatal(err)
	}
	mediaType, _, err := mime.ParseMediaType(parsed.Header.Get("Content-Type"))
	if err != nil || mediaType != "text/plain" {
		t.Fatalf("text-only message content type = %q, err=%v", parsed.Header.Get("Content-Type"), err)
	}
	body, err := io.ReadAll(quotedprintable.NewReader(parsed.Body))
	if err != nil || string(body) != "A plain report\r\n" {
		t.Fatalf("text-only body = %q, err=%v", body, err)
	}
}

func TestBuildMessageRejectsInjectionAndInvalidRecipients(t *testing.T) {
	cfg := smtpTestConfig()
	for _, message := range []Message{
		{To: "person@example.test\r\nBcc: other@example.test", Subject: "hello", Plain: "body"},
		{To: "person@example.test", Subject: "hello\nBcc: other@example.test", Plain: "body"},
		{To: "person@example.test, other@example.test", Subject: "hello", Plain: "body"},
		{To: "person@example.test", Subject: "hello", Plain: "  \n"},
	} {
		if _, err := buildMessage(cfg, message); err == nil {
			t.Fatalf("message accepted unsafe input: %#v", message)
		}
	}
	cfg.FromName = "Quotes\r\nBcc: x@example.test"
	if _, err := buildMessage(cfg, Message{To: "person@example.test", Subject: "hello", Plain: "body"}); err == nil {
		t.Fatal("CR/LF From name accepted")
	}
}

func TestTemplateDefaultsValidationReloadAndReset(t *testing.T) {
	directory := t.TempDir()
	loggerEvents := make([]string, 0)
	notifier := &Notifier{cfg: Config{ConfigDir: directory, AppName: "Quotes", AppURL: "https://quotes.example.test", FQDN: "quotes.example.test", Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }}, logger: func(_, event string, _ map[string]string) { loggerEvents = append(loggerEvents, event) }}
	message, err := notifier.Render("backup_complete", map[string]string{"filename": "quotes.tar.gz", "size": "100 bytes"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message.Subject, "Quotes") || !strings.Contains(message.Plain, "quotes.tar.gz") || message.HTML == "" {
		t.Fatalf("default template not rendered: %#v", message)
	}
	customDirectory := filepath.Join(directory, "template", "email")
	if err := os.MkdirAll(customDirectory, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(customDirectory, "test.txt")
	if err := os.WriteFile(path, []byte("Subject: Hello {app_name}\n---\nHello {fqdn}"), 0600); err != nil {
		t.Fatal(err)
	}
	custom, err := notifier.Render("test", nil)
	if err != nil || custom.Subject != "Hello Quotes" || !strings.Contains(custom.Plain, "quotes.example.test") {
		t.Fatalf("custom template was not live-loaded: %#v, %v", custom, err)
	}
	if err := os.WriteFile(path, []byte("Subject: {bad}\n---\nHello"), 0600); err != nil {
		t.Fatal(err)
	}
	fallback, err := notifier.Render("test", nil)
	if err != nil || fallback.Subject == "" {
		t.Fatalf("invalid custom template did not fall back: %#v, %v", fallback, err)
	}
	if len(loggerEvents) == 0 {
		t.Fatal("invalid custom template was not logged")
	}
	if err := notifier.ResetTemplate("test"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("custom template was not reset: %v", err)
	}
}

func TestPreviewTemplatesValidatesAndRendersEveryEmbeddedTemplate(t *testing.T) {
	previews, problems := PreviewTemplates("", map[string]string{"app_name": "Quotes test", "fqdn": "quotes.example.test"})
	if len(problems) != 0 {
		t.Fatalf("embedded templates failed validation: %v", problems)
	}
	if len(previews) != len(TemplateNames()) {
		t.Fatalf("preview count = %d, want %d", len(previews), len(TemplateNames()))
	}
	for _, preview := range previews {
		if preview.Subject == "" || preview.Body == "" {
			t.Errorf("template %s has an empty rendered field", preview.Name)
		}
		if strings.Contains(preview.Subject, "{app_name}") || strings.Contains(preview.Body, "{app_name}") {
			t.Errorf("template %s was not rendered", preview.Name)
		}
	}
}

func TestSecurityReportStatusTemplateContainsOnlyTrackingAndStatus(t *testing.T) {
	notifier := &Notifier{cfg: Config{AppName: "Quotes"}}
	message, err := notifier.Render("security_report_status", map[string]string{
		"tracking_id": "sec_abc123",
		"status":      "triaged",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(message.Subject, "Security Report Status - Quotes") || !strings.Contains(message.Plain, "sec_abc123") || !strings.Contains(message.Plain, "triaged") {
		t.Fatalf("status notification omitted required data: %#v", message)
	}
	for _, forbidden := range []string{"report body", "researcher email", "component", "severity", "comment"} {
		if strings.Contains(strings.ToLower(message.Plain), forbidden) {
			t.Errorf("status notification includes forbidden report content %q", forbidden)
		}
	}
}

func TestLocalizedEmailDefaultsRenderForEveryLocale(t *testing.T) {
	sample := map[string]string{"app_name": "Quotes test", "fqdn": "quotes.example.test", "app_url": "https://quotes.example.test"}
	for _, language := range i18n.Languages() {
		previews, problems := PreviewTemplates("", sample, language.Code)
		if len(problems) != 0 {
			t.Errorf("locale %s has invalid email templates: %v", language.Code, problems)
			continue
		}
		if len(previews) != len(TemplateNames()) {
			t.Errorf("locale %s rendered %d email templates, want %d", language.Code, len(previews), len(TemplateNames()))
		}
		for _, preview := range previews {
			if strings.Contains(preview.Subject, "email.templates.") || strings.Contains(preview.Body, "email.templates.") {
				t.Errorf("locale %s rendered translation key in %s", language.Code, preview.Name)
			}
		}
	}
}

func TestTemplateServiceHelpersAndDisabledSends(t *testing.T) {
	directory := t.TempDir()
	notifier := &Notifier{cfg: Config{ConfigDir: directory}, logger: func(string, string, map[string]string) {}}
	if got, want := notifier.TemplateDir(), filepath.Join(directory, "template", "email"); got != want {
		t.Fatalf("TemplateDir() = %q, want %q", got, want)
	}
	if got := (&Notifier{}).TemplateDir(); got != "" {
		t.Fatalf("TemplateDir() without a config directory = %q, want empty", got)
	}
	if problems := notifier.ValidateTemplates(nil); len(problems) != 0 {
		t.Fatalf("embedded templates failed validation: %v", problems)
	}
	if err := notifier.SendTemplate(context.Background(), "test", "person@example.test", nil); !errors.Is(err, ErrDisabled) {
		t.Fatalf("SendTemplate() without SMTP = %v, want ErrDisabled", err)
	}
	if err := notifier.SendTest(context.Background(), "person@example.test"); !errors.Is(err, ErrDisabled) {
		t.Fatalf("SendTest() without SMTP = %v, want ErrDisabled", err)
	}
}

func TestStartDisabledMailerAndBase64WriterError(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	mailer, err := Start(ctx, Config{SMTP: SMTPConfig{Host: "127.0.0.1", Port: "1", TLS: "none"}}, func(string, string, map[string]string) {})
	if err != nil {
		t.Fatalf("Start() with unavailable autodetection should still return a disabled mailer: %v", err)
	}
	if mailer.Status().Enabled {
		t.Fatal("mailer enabled without a reachable SMTP server")
	}
	if err := mailer.Close(); err != nil {
		t.Fatal(err)
	}
	if err := writeBase64Wrapped(errorWriter{}, []byte("payload")); err == nil {
		t.Fatal("base64 writer failure was ignored")
	}
}

type errorWriter struct{}

func (errorWriter) Write([]byte) (int, error) { return 0, errors.New("write failed") }

func TestAutoDetectionOrderingEnvironmentAndQueueDisabled(t *testing.T) {
	cfg := Config{FQDN: "example.test", GatewayIP: "10.0.0.1", GlobalIPv4: "203.0.113.8"}
	hosts := autodetectHosts(cfg)
	want := []string{"127.0.0.1", "172.17.0.1", "10.0.0.1", "example.test", "203.0.113.8", "mail.example.test", "smtp.example.test"}
	if fmt.Sprint(hosts) != fmt.Sprint(want) {
		t.Fatalf("host order = %v, want %v", hosts, want)
	}
	t.Setenv("SMTP_HOST", "relay.example.test")
	t.Setenv("SMTP_PORT", "2525")
	t.Setenv("SMTP_USERNAME", "notify")
	t.Setenv("SMTP_PASSWORD", "secret")
	t.Setenv("SMTP_TLS", "starttls")
	t.Setenv("SMTP_FROM_NAME", "Example")
	t.Setenv("SMTP_FROM_EMAIL", "notify@example.test")
	configured := applyEnvironment(Config{})
	if configured.SMTP.Host != "relay.example.test" || configured.SMTP.Port != "2525" || configured.SMTP.Username != "notify" || configured.SMTP.Password != "secret" || configured.SMTP.TLS != "starttls" || configured.FromName != "Example" || configured.FromEmail != "notify@example.test" {
		t.Fatalf("SMTP env vars were not applied: host=%q port=%q username=%q tls=%q from=%q", configured.SMTP.Host, configured.SMTP.Port, configured.SMTP.Username, configured.SMTP.TLS, configured.FromEmail)
	}
	notifier := &Notifier{cfg: Config{}, logger: func(string, string, map[string]string) {}, queue: make(chan sendRequest, 1), stop: make(chan struct{}), done: make(chan struct{})}
	if err := notifier.Send(context.Background(), Message{To: "person@example.test", Subject: "test", Plain: "body"}); !errors.Is(err, ErrDisabled) {
		t.Fatalf("disabled SMTP should not enqueue: %v", err)
	}
	if len(notifier.queue) != 0 {
		t.Fatal("email was queued without SMTP")
	}
}

func TestMalformedTLSModeAndPortFallBack(t *testing.T) {
	if !validPort("587") || validPort("0") || validPort("65536") {
		t.Fatal("SMTP port validation failed")
	}
	if validTLSMode("unsafe") || !validTLSMode("auto") {
		t.Fatal("SMTP TLS mode validation failed")
	}
}

func TestNotifierLifecycleSendsAndReloads(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	server := &smtpServer{address: listener.Addr().String()}
	go func() {
		for range 3 {
			connection, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			serveSMTPCommands(connection, tls.Certificate{}, false, server)
			_ = connection.Close()
		}
	}()
	_, port, err := net.SplitHostPort(listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cfg := smtpTestConfig()
	cfg.SMTP = SMTPConfig{Host: "127.0.0.1", Port: port, TLS: "none"}
	cfg.RetryDelay = time.Millisecond
	notifier, err := New(context.Background(), cfg, func(string, string, map[string]string) {})
	if err != nil {
		t.Fatal(err)
	}
	if status := notifier.Status(); !status.Configured || !status.Enabled || status.Port == 0 {
		t.Fatalf("SMTP status = %#v", status)
	}
	if detected := notifier.DetectedAddress(); detected != listener.Addr().String() {
		t.Fatalf("detected SMTP address = %q", detected)
	}
	if name, address, host := notifier.Sender(); name != "Quotes" || address != "no-reply@example.test" || host != "example.test" {
		t.Fatalf("sender = (%q, %q, %q)", name, address, host)
	}
	message := Message{To: "person@example.test", Subject: "Status", Plain: "A test notification"}
	if err := notifier.Send(context.Background(), message); err != nil {
		t.Fatalf("Send() failed: %v", err)
	}
	if err := notifier.Reload(context.Background(), cfg); err != nil {
		t.Fatalf("Reload() failed: %v", err)
	}
	if err := notifier.Close(); err != nil {
		t.Fatal(err)
	}
	if err := notifier.Close(); err != nil {
		t.Fatalf("Close() was not idempotent: %v", err)
	}
	if err := notifier.Send(context.Background(), message); err == nil || !strings.Contains(err.Error(), "closed") {
		t.Fatalf("Send() after Close() = %v", err)
	}
}

func smtpTestConfig() Config {
	return Config{SMTP: SMTPConfig{Port: "587", TLS: "auto"}, FromName: "Quotes", FromEmail: "no-reply@example.test", FQDN: "example.test", AppName: "Quotes", ConnectTimeout: time.Second, WriteTimeout: time.Second, Now: func() time.Time { return time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC) }}
}

type smtpServer struct {
	address string
	tlsSeen atomic.Bool
}

func newSMTPTestServer(t *testing.T, startTLS, implicit bool) *smtpServer {
	t.Helper()
	certificateServer := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certificate := certificateServer.TLS.Certificates[0]
	certificateServer.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &smtpServer{address: listener.Addr().String()}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		connection, err := listener.Accept()
		if err != nil {
			return
		}
		defer func() { _ = connection.Close() }()
		if implicit {
			connection = tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
			if err := connection.(*tls.Conn).Handshake(); err != nil {
				return
			}
			server.tlsSeen.Store(true)
		}
		serveSMTPCommands(connection, certificate, startTLS, server)
	}()
	return server
}

func serveSMTPCommands(connection net.Conn, certificate tls.Certificate, startTLS bool, server *smtpServer) {
	reader := bufio.NewReader(connection)
	writer := bufio.NewWriter(connection)
	write := func(value string) bool {
		_, err := io.WriteString(writer, value+"\r\n")
		if err != nil {
			return false
		}
		return writer.Flush() == nil
	}
	if !write("220 local.test ESMTP ready") {
		return
	}
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(strings.ToUpper(command), "EHLO ") || strings.HasPrefix(strings.ToUpper(command), "HELO "):
			if startTLS {
				if !write("250-local.test") || !write("250-STARTTLS") || !write("250 OK") {
					return
				}
			} else if !write("250 local.test") {
				return
			}
		case strings.EqualFold(command, "STARTTLS"):
			if !startTLS || !write("220 begin TLS") {
				return
			}
			tlsConnection := tls.Server(connection, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
			if err := tlsConnection.Handshake(); err != nil {
				return
			}
			server.tlsSeen.Store(true)
			connection = tlsConnection
			reader = bufio.NewReader(connection)
			writer = bufio.NewWriter(connection)
		case strings.EqualFold(command, "QUIT"):
			_ = write("221 bye")
			return
		case strings.EqualFold(command, "DATA"):
			if !write("354 continue") {
				return
			}
			for {
				line, err := reader.ReadString('\n')
				if err != nil {
					return
				}
				if strings.TrimSpace(line) == "." {
					break
				}
			}
			if !write("250 accepted") {
				return
			}
		default:
			if !write("250 accepted") {
				return
			}
		}
	}
}
