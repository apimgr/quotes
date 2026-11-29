package notification

import (
	"context"
	"errors"
	"log"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
)

var ErrDisabled = errors.New("email features require SMTP configuration")

type SMTPConfig struct {
	Host     string
	Port     string
	Username string
	Password string
	TLS      string
}

type Config struct {
	SMTP           SMTPConfig
	FromName       string
	FromEmail      string
	ReplyTo        string
	AppName        string
	AppURL         string
	FQDN           string
	OnionURL       string
	OnionAddress   string
	I2PURL         string
	I2PAddress     string
	ConfigDir      string
	Language       string
	QueueSize      int
	RetryAttempts  int
	RetryDelay     time.Duration
	ConnectTimeout time.Duration
	WriteTimeout   time.Duration
	GatewayIP      string
	GlobalIPv4     string
	Now            func() time.Time
}

type LogFunc func(level, event string, fields map[string]string)

type Message struct {
	To             string
	ReplyTo        string
	Subject        string
	Plain          string
	HTML           string
	TextOnly       bool
	Attachment     []byte
	AttachmentType string
}

type Status struct {
	Configured bool
	Enabled    bool
	Host       string
	Port       int
	TLS        string
}

type Notifier struct {
	sendMu sync.RWMutex
	mu     sync.RWMutex
	cfg    Config
	status Status
	logger LogFunc
	queue  chan sendRequest
	stop   chan struct{}
	done   chan struct{}
	closed bool
}

// Mailer is the SMTP-backed email notification service.
type Mailer = Notifier

type sendRequest struct {
	ctx  context.Context
	msg  Message
	done chan error
}

func New(ctx context.Context, cfg Config, logger LogFunc) (*Notifier, error) {
	if logger == nil {
		logger = func(level, event string, fields map[string]string) {
			log.Printf("level=%s event=%s fields=%v", level, event, fields)
		}
	}
	cfg = applyEnvironment(cfg)
	if normalized := i18n.Normalize(cfg.Language); normalized != "" {
		cfg.Language = normalized
	} else {
		cfg.Language = "en"
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.QueueSize <= 0 {
		cfg.QueueSize = 64
	}
	if cfg.RetryAttempts <= 0 {
		cfg.RetryAttempts = 3
	}
	if cfg.RetryDelay <= 0 {
		cfg.RetryDelay = time.Second
	}
	if cfg.ConnectTimeout <= 0 {
		cfg.ConnectTimeout = 5 * time.Second
	}
	if cfg.WriteTimeout <= 0 {
		cfg.WriteTimeout = 10 * time.Second
	}
	cfg = normalizeSMTPSettings(cfg, logger)
	if cfg.FromName == "" {
		cfg.FromName = cfg.AppName
	}
	if cfg.FromName == "" {
		cfg.FromName = "quotes"
	}
	if cfg.FQDN == "" {
		cfg.FQDN = "localhost"
	}
	if cfg.GatewayIP == "" {
		cfg.GatewayIP = detectGatewayIPv4()
	}
	if cfg.GlobalIPv4 == "" {
		cfg.GlobalIPv4 = detectGlobalIPv4()
	}
	if cfg.FromEmail == "" {
		cfg.FromEmail = "no-reply@" + cfg.FQDN
	}
	if cfg.AppURL == "" {
		cfg.AppURL = "https://" + cfg.FQDN
	}
	if cfg.AppName == "" {
		cfg.AppName = "quotes"
	}
	n := &Notifier{cfg: cfg, logger: logger, queue: make(chan sendRequest, cfg.QueueSize), stop: make(chan struct{}), done: make(chan struct{})}
	if strings.TrimSpace(cfg.SMTP.Host) == "" {
		for _, host := range autodetectHosts(cfg) {
			for _, port := range []string{"25", "465", "587"} {
				probe := cfg.SMTP
				probe.Host, probe.Port = host, port
				if err := testSMTP(ctx, cfg, probe); err == nil {
					n.cfg.SMTP.Host, n.cfg.SMTP.Port = host, port
					n.status = Status{Configured: true, Enabled: true, Host: host, Port: portNumber(port), TLS: cfg.SMTP.TLS}
					logger("info", "email.smtp_detected", map[string]string{"host": host, "port": port})
					break
				}
			}
			if n.status.Enabled {
				break
			}
		}
		if !n.status.Enabled {
			logger("warn", "email.smtp_not_configured", map[string]string{"email.configured": "false"})
		}
	} else {
		n.status = Status{Configured: true, Enabled: false, Host: cfg.SMTP.Host, Port: portNumber(cfg.SMTP.Port), TLS: cfg.SMTP.TLS}
		err := testSMTP(ctx, cfg, cfg.SMTP)
		if err != nil {
			logger("warn", "email.smtp_unavailable", map[string]string{"host": cfg.SMTP.Host, "port": cfg.SMTP.Port, "error": safeError(err)})
		} else {
			n.status = Status{Configured: true, Enabled: true, Host: cfg.SMTP.Host, Port: portNumber(cfg.SMTP.Port), TLS: cfg.SMTP.TLS}
		}
	}
	if n.status.Enabled && isPrivateIP(n.cfg.SMTP.Host) && n.cfg.SMTP.TLS != "none" {
		logger("info", "email.smtp_private_ip_tls_verification_skipped", map[string]string{"host": n.cfg.SMTP.Host})
	}
	go n.run()
	return n, nil
}

// Start initializes SMTP, checks the connection, and starts the bounded send queue.
func Start(ctx context.Context, cfg Config, logger LogFunc) (*Mailer, error) {
	return New(ctx, cfg, logger)
}

func (n *Notifier) Status() Status {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.status
}

func (n *Notifier) DetectedAddress() string {
	n.mu.RLock()
	defer n.mu.RUnlock()
	if !n.status.Enabled {
		return ""
	}
	return net.JoinHostPort(n.status.Host, strconv.Itoa(n.status.Port))
}

func (n *Notifier) Sender() (string, string, string) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.cfg.FromName, n.cfg.FromEmail, n.cfg.FQDN
}

func (n *Notifier) Reload(ctx context.Context, cfg Config) error {
	updated, err := New(ctx, cfg, n.logger)
	if err != nil {
		return err
	}
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		_ = updated.Close()
		return errors.New("notification service is closed")
	}
	n.cfg, n.status = updated.cfg, updated.status
	n.mu.Unlock()
	_ = updated.Close()
	return nil
}

func applyEnvironment(cfg Config) Config {
	if value, ok := os.LookupEnv("SMTP_HOST"); ok {
		cfg.SMTP.Host = value
	}
	if value, ok := os.LookupEnv("SMTP_PORT"); ok {
		cfg.SMTP.Port = value
	}
	if value, ok := os.LookupEnv("SMTP_USERNAME"); ok {
		cfg.SMTP.Username = value
	}
	if value, ok := os.LookupEnv("SMTP_PASSWORD"); ok {
		cfg.SMTP.Password = value
	}
	if value, ok := os.LookupEnv("SMTP_TLS"); ok {
		cfg.SMTP.TLS = value
	}
	if value, ok := os.LookupEnv("SMTP_FROM_NAME"); ok {
		cfg.FromName = value
	}
	if value, ok := os.LookupEnv("SMTP_FROM_EMAIL"); ok {
		cfg.FromEmail = value
	}
	return cfg
}

func normalizeSMTPSettings(cfg Config, logger LogFunc) Config {
	if cfg.SMTP.Port == "" {
		cfg.SMTP.Port = "587"
	}
	if !validPort(cfg.SMTP.Port) {
		logger("warn", "email.smtp_invalid_port", map[string]string{"key": "server.notifications.email.smtp.port", "default": "587"})
		cfg.SMTP.Port = "587"
	}
	cfg.SMTP.TLS = strings.ToLower(strings.TrimSpace(cfg.SMTP.TLS))
	if cfg.SMTP.TLS == "" {
		cfg.SMTP.TLS = "auto"
	}
	if !validTLSMode(cfg.SMTP.TLS) {
		logger("warn", "email.smtp_invalid_tls", map[string]string{"key": "server.notifications.email.smtp.tls", "default": "auto"})
		cfg.SMTP.TLS = "auto"
	}
	return cfg
}

func (n *Notifier) Send(ctx context.Context, message Message) error {
	if ctx == nil {
		ctx = context.Background()
	}
	n.sendMu.RLock()
	n.mu.RLock()
	if n.closed {
		n.mu.RUnlock()
		n.sendMu.RUnlock()
		return errors.New("notification service is closed")
	}
	enabled := n.status.Enabled
	n.mu.RUnlock()
	if !enabled {
		n.sendMu.RUnlock()
		return ErrDisabled
	}
	if _, err := buildMessage(n.configSnapshot(), message); err != nil {
		n.sendMu.RUnlock()
		return err
	}
	request := sendRequest{ctx: ctx, msg: message, done: make(chan error, 1)}
	select {
	case n.queue <- request:
	case <-ctx.Done():
		n.sendMu.RUnlock()
		return ctx.Err()
	case <-n.stop:
		n.sendMu.RUnlock()
		return errors.New("notification service is closed")
	}
	n.sendMu.RUnlock()
	select {
	case err := <-request.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-n.stop:
		return errors.New("notification service is closed")
	}
}

func (n *Notifier) SendTemplate(ctx context.Context, name, recipient string, values map[string]string) error {
	message, err := n.Render(name, values)
	if err != nil {
		return err
	}
	message.To = recipient
	return n.Send(ctx, message)
}

func (n *Notifier) run() {
	defer close(n.done)
	for {
		select {
		case request := <-n.queue:
			err := n.deliverWithRetry(request.ctx, request.msg)
			if err == nil {
				n.logger("info", "email.send_succeeded", map[string]string{"recipient": redactAddress(request.msg.To)})
			} else {
				n.logger("warn", "email.send_failed", map[string]string{"recipient": redactAddress(request.msg.To), "error": safeError(err)})
			}
			request.done <- err
		case <-n.stop:
			n.drain()
			return
		}
	}
}

func (n *Notifier) drain() {
	for {
		select {
		case request := <-n.queue:
			request.done <- errors.New("notification service is closed")
		default:
			return
		}
	}
}

func (n *Notifier) deliverWithRetry(ctx context.Context, message Message) error {
	cfg := n.configSnapshot()
	var last error
	for attempt := 0; attempt < cfg.RetryAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		last = n.deliver(ctx, message)
		if last == nil {
			return nil
		}
		if attempt+1 < cfg.RetryAttempts {
			timer := time.NewTimer(cfg.RetryDelay * time.Duration(1<<attempt))
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-n.stop:
				timer.Stop()
				return errors.New("notification service is closed")
			}
		}
	}
	return last
}

func (n *Notifier) Close() error {
	n.sendMu.Lock()
	n.mu.Lock()
	if n.closed {
		n.mu.Unlock()
		n.sendMu.Unlock()
		<-n.done
		return nil
	}
	n.closed = true
	close(n.stop)
	n.mu.Unlock()
	n.sendMu.Unlock()
	<-n.done
	return nil
}

func (n *Notifier) configSnapshot() Config { n.mu.RLock(); defer n.mu.RUnlock(); return n.cfg }
