package notification

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/smtp"
	"strconv"
	"strings"
	"time"
)

func (n *Notifier) deliver(ctx context.Context, message Message) error {
	cfg := n.configSnapshot()
	raw, client, secure, err := openSMTP(ctx, cfg, cfg.SMTP)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	defer func() { _ = client.Close() }()
	if cfg.SMTP.Username != "" || cfg.SMTP.Password != "" {
		if !secure {
			return errors.New("SMTP authentication requires TLS")
		}
		if err := client.Auth(smtp.PlainAuth("", cfg.SMTP.Username, cfg.SMTP.Password, cfg.SMTP.Host)); err != nil {
			return fmt.Errorf("SMTP authentication: %w", err)
		}
	}
	built, err := buildMessage(cfg, message)
	if err != nil {
		return err
	}
	from, err := parseSingleAddress(built.envelopeFrom)
	if err != nil {
		return fmt.Errorf("invalid SMTP sender: %w", err)
	}
	to, err := parseSingleAddress(message.To)
	if err != nil {
		return fmt.Errorf("invalid SMTP recipient: %w", err)
	}
	if err := client.Mail(from); err != nil {
		return fmt.Errorf("SMTP MAIL FROM: %w", err)
	}
	if err := client.Rcpt(to); err != nil {
		return fmt.Errorf("SMTP RCPT TO: %w", err)
	}
	writer, err := client.Data()
	if err != nil {
		return fmt.Errorf("SMTP DATA: %w", err)
	}
	if _, err := writer.Write(built.data); err != nil {
		_ = writer.Close()
		return fmt.Errorf("write SMTP message: %w", err)
	}
	if err := writer.Close(); err != nil {
		return fmt.Errorf("finish SMTP message: %w", err)
	}
	return nil
}

func testSMTP(ctx context.Context, cfg Config, smtpConfig SMTPConfig) error {
	raw, client, _, err := openSMTP(ctx, cfg, smtpConfig)
	if err != nil {
		return err
	}
	defer func() { _ = raw.Close() }()
	return client.Quit()
}

func openSMTP(ctx context.Context, cfg Config, smtpConfig SMTPConfig) (net.Conn, *smtp.Client, bool, error) {
	port, err := strconv.Atoi(smtpConfig.Port)
	if err != nil || port < 1 || port > 65535 {
		return nil, nil, false, errors.New("invalid SMTP port")
	}
	if strings.TrimSpace(smtpConfig.Host) == "" {
		return nil, nil, false, errors.New("SMTP host is empty")
	}
	address := net.JoinHostPort(smtpConfig.Host, smtpConfig.Port)
	return openSMTPAt(ctx, cfg, smtpConfig, address, port)
}

func openSMTPAt(ctx context.Context, cfg Config, smtpConfig SMTPConfig, address string, port int) (net.Conn, *smtp.Client, bool, error) {
	dialer := net.Dialer{Timeout: cfg.ConnectTimeout}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, false, fmt.Errorf("connect to SMTP server: %w", err)
	}
	_ = conn.SetDeadline(time.Now().Add(cfg.WriteTimeout))
	implicit := usesImplicitTLS(smtpConfig, port)
	secure := false
	if implicit {
		tlsConn := tls.Client(conn, tlsConfiguration(smtpConfig.Host))
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, nil, false, fmt.Errorf("SMTP TLS handshake: %w", err)
		}
		conn = tlsConn
		secure = true
	}
	client, err := smtp.NewClient(conn, smtpConfig.Host)
	if err != nil {
		_ = conn.Close()
		return nil, nil, false, fmt.Errorf("SMTP EHLO: %w", err)
	}
	if !implicit && smtpConfig.TLS != "none" {
		supportsSTARTTLS, _ := client.Extension("STARTTLS")
		mustUpgrade := smtpConfig.TLS == "starttls"
		if mustUpgrade && !supportsSTARTTLS {
			_ = client.Close()
			_ = conn.Close()
			return nil, nil, false, errors.New("SMTP server does not offer required STARTTLS")
		}
		if supportsSTARTTLS {
			if err := client.StartTLS(tlsConfiguration(smtpConfig.Host)); err != nil {
				_ = client.Close()
				_ = conn.Close()
				return nil, nil, false, fmt.Errorf("SMTP STARTTLS: %w", err)
			}
			secure = true
		}
	}
	if !secure && (smtpConfig.Username != "" || smtpConfig.Password != "") {
		_ = client.Close()
		_ = conn.Close()
		return nil, nil, false, errors.New("SMTP credentials require a TLS connection")
	}
	return conn, client, secure, nil
}

func tlsConfiguration(configuredHost string) *tls.Config {
	configuration := &tls.Config{ServerName: configuredHost, MinVersion: tls.VersionTLS12}
	if isPrivateIP(configuredHost) {
		configuration.InsecureSkipVerify = true
	}
	return configuration
}

func isPrivateIP(host string) bool {
	address, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil {
		return false
	}
	address = address.Unmap()
	if address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() {
		return true
	}
	if address.Is4() {
		shared, err := netip.ParsePrefix("100.64.0.0/10")
		return err == nil && shared.Contains(address)
	}
	return false
}

func autodetectHosts(cfg Config) []string {
	items := []string{"127.0.0.1", "172.17.0.1", cfg.GatewayIP, cfg.FQDN, cfg.GlobalIPv4}
	if cfg.FQDN != "" {
		items = append(items, "mail."+cfg.FQDN, "smtp."+cfg.FQDN)
	}
	seen := make(map[string]bool, len(items))
	result := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item != "" && !seen[item] {
			seen[item] = true
			result = append(result, item)
		}
	}
	return result
}

func detectGatewayIPv4() string {
	connection, err := net.DialTimeout("udp4", "8.8.8.8:80", 200*time.Millisecond)
	if err != nil {
		return ""
	}
	defer func() { _ = connection.Close() }()
	address, ok := connection.LocalAddr().(*net.UDPAddr)
	if !ok || address.IP.To4() == nil {
		return ""
	}
	return address.IP.String()
}

func detectGlobalIPv4() string {
	interfaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, networkInterface := range interfaces {
		if networkInterface.Flags&net.FlagUp == 0 || networkInterface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addresses, err := networkInterface.Addrs()
		if err != nil {
			continue
		}
		for _, item := range addresses {
			var ip net.IP
			switch value := item.(type) {
			case *net.IPNet:
				ip = value.IP
			case *net.IPAddr:
				ip = value.IP
			}
			if ipv4 := ip.To4(); ipv4 != nil && !ipv4.IsPrivate() && !ipv4.IsLoopback() && !ipv4.IsLinkLocalUnicast() {
				return ipv4.String()
			}
		}
	}
	return ""
}

func validPort(value string) bool {
	port, err := strconv.Atoi(value)
	return err == nil && port > 0 && port <= 65535
}

func usesImplicitTLS(config SMTPConfig, port int) bool {
	return config.TLS == "tls" || (config.TLS == "auto" && port == 465)
}

func validTLSMode(value string) bool {
	return value == "auto" || value == "starttls" || value == "tls" || value == "none"
}
func portNumber(value string) int { port, _ := strconv.Atoi(value); return port }

func safeError(err error) string {
	if err == nil {
		return ""
	}
	message := strings.ReplaceAll(err.Error(), "\n", " ")
	message = strings.ReplaceAll(message, "\r", " ")
	if len(message) > 240 {
		message = message[:240]
	}
	return message
}

func redactAddress(raw string) string {
	address, err := parseSingleAddress(raw)
	if err != nil {
		return "[redacted]"
	}
	separator := strings.LastIndexByte(address, '@')
	if separator < 1 || separator == len(address)-1 {
		return "[redacted]"
	}
	return address[:1] + "***" + address[separator:]
}
