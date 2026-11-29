package ssl

import (
	"context"
	"crypto"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-acme/lego/v5/acme"
	"github.com/go-acme/lego/v5/certcrypto"
	"github.com/go-acme/lego/v5/certificate"
	"github.com/go-acme/lego/v5/challenge"
	legoclient "github.com/go-acme/lego/v5/lego"
	legodns "github.com/go-acme/lego/v5/providers/dns"
	"github.com/go-acme/lego/v5/registration"
	xacme "golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"
)

// Config holds SSL/TLS configuration
type Config struct {
	Enabled     bool
	CertPath    string
	Cert        string
	Key         string
	MinVersion  uint16
	LetsEncrypt LetsEncryptConfig
}

// LetsEncryptConfig holds Let's Encrypt settings
type LetsEncryptConfig struct {
	Enabled         bool
	Email           string
	Challenge       string // http-01, tls-alpn-01, dns-01
	Staging         bool
	DNSProviderType string
	DNSProviderKey  string
	DNSCredentials  map[string]string
	RFC2136Server   string
	RFC2136Name     string
	RFC2136Algo     string
}

var dnsCredentialEnvironmentMu sync.Mutex

const dnsRenewBefore = 30 * 24 * time.Hour

type dnsACMEUser struct {
	Email        string                `json:"email"`
	KeyPEM       string                `json:"private_key"`
	Registration *acme.ExtendedAccount `json:"registration,omitempty"`
	privateKey   crypto.Signer
}

func (u *dnsACMEUser) GetEmail() string                       { return u.Email }
func (u *dnsACMEUser) GetRegistration() *acme.ExtendedAccount { return u.Registration }
func (u *dnsACMEUser) GetPrivateKey() crypto.Signer           { return u.privateKey }

// NewDNSChallengeProvider builds any provider registered by lego. Credential
// values exist in the process environment only during lego's constructor call.
func NewDNSChallengeProvider(providerName string, credentials map[string]string) (challenge.Provider, error) {
	return newDNSChallengeProvider(providerName, credentials, legodns.NewDNSChallengeProviderByName)
}

func newDNSChallengeProvider(providerName string, credentials map[string]string, factory func(string) (challenge.Provider, error)) (challenge.Provider, error) {
	providerName = strings.ToLower(strings.TrimSpace(providerName))
	if providerName == "rfc2136" {
		providerName = "dnsupdate"
	}
	if providerName == "" {
		return nil, errors.New("DNS provider name is required")
	}
	if factory == nil {
		return nil, errors.New("DNS provider constructor is unavailable")
	}
	credentials = canonicalDNSCredentials(providerName, credentials)
	for name := range credentials {
		if strings.TrimSpace(name) == "" || strings.ContainsAny(name, "=\x00") {
			return nil, errors.New("DNS credential variable name is invalid")
		}
	}
	dnsCredentialEnvironmentMu.Lock()
	defer dnsCredentialEnvironmentMu.Unlock()
	previous := make(map[string]struct {
		value   string
		present bool
	}, len(credentials))
	for name, value := range credentials {
		old, present := os.LookupEnv(name)
		previous[name] = struct {
			value   string
			present bool
		}{value: old, present: present}
		if err := os.Setenv(name, value); err != nil {
			restoreDNSCredentialEnvironment(previous)
			return nil, fmt.Errorf("set DNS credential variable %s: %w", name, err)
		}
	}
	defer restoreDNSCredentialEnvironment(previous)
	provider, err := factory(providerName)
	if err != nil {
		return nil, sanitizeDNSProviderError(providerName, credentials, err)
	}
	if provider == nil {
		return nil, fmt.Errorf("DNS provider %q constructor returned no provider", providerName)
	}
	return provider, nil
}

func canonicalDNSCredentials(provider string, credentials map[string]string) map[string]string {
	result := make(map[string]string, len(credentials)+2)
	for name, value := range credentials {
		result[name] = value
		if (provider == "dnsupdate" || provider == "rfc2136") && strings.HasPrefix(name, "RFC2136_") {
			canonical := "DNSUPDATE_" + strings.TrimPrefix(name, "RFC2136_")
			if _, exists := result[canonical]; !exists {
				result[canonical] = value
			}
		}
	}
	return result
}

func restoreDNSCredentialEnvironment(previous map[string]struct {
	value   string
	present bool
}) {
	for name, old := range previous {
		if old.present {
			_ = os.Setenv(name, old.value)
		} else {
			_ = os.Unsetenv(name)
		}
	}
}

func sanitizeDNSProviderError(provider string, credentials map[string]string, cause error) error {
	message := "provider configuration is invalid"
	if cause != nil {
		safe := cause.Error()
		values := make([]string, 0, len(credentials))
		for _, value := range credentials {
			if value != "" {
				values = append(values, value)
			}
		}
		sort.Slice(values, func(i, j int) bool { return len(values[i]) > len(values[j]) })
		for _, value := range values {
			safe = strings.ReplaceAll(safe, value, "[redacted]")
		}
		variable := regexp.MustCompile(`\b[A-Z][A-Z0-9]*_[A-Z0-9_]+\b`).FindString(safe)
		if variable == "" {
			keys := make([]string, 0, len(credentials))
			for key := range credentials {
				if regexp.MustCompile(`^[A-Z][A-Z0-9]*_[A-Z0-9_]+$`).MatchString(key) {
					keys = append(keys, key)
				}
			}
			sort.Strings(keys)
			if len(keys) == 1 {
				variable = keys[0]
			}
		}
		if variable != "" {
			message = "credential variable " + variable + " is missing or invalid"
		}
	}
	return fmt.Errorf("DNS provider %q: %s", provider, message)
}

// ConfigureDNS01Challenge validates and installs lego's DNS-01 provider on an
// ACME client. The provider receives credentials through the constructor only.
func ConfigureDNS01Challenge(client *legoclient.Client, providerName string, credentials map[string]string) error {
	if client == nil || client.Challenge == nil {
		return errors.New("ACME challenge manager is unavailable")
	}
	provider, err := NewDNSChallengeProvider(providerName, credentials)
	if err != nil {
		return err
	}
	if err := client.Challenge.SetDNS01Provider(provider); err != nil {
		return fmt.Errorf("configure DNS-01 provider %q: %w", providerName, err)
	}
	return nil
}

// ValidateDNSProvider constructs and discards the configured DNS solver
// without making a DNS request. Call it on startup and before certificate
// requests.
func (m *Manager) ValidateDNSProvider() error {
	if m == nil || !strings.EqualFold(strings.TrimSpace(m.config.LetsEncrypt.Challenge), "dns-01") {
		return nil
	}
	provider, err := NewDNSChallengeProvider(m.config.LetsEncrypt.DNSProviderType, m.config.LetsEncrypt.DNSCredentials)
	if err != nil {
		return err
	}
	if provider == nil {
		return errors.New("DNS provider is unavailable")
	}
	return nil
}

// Manager handles SSL/TLS certificates
type Manager struct {
	config      Config
	certManager *autocert.Manager
	dnsCert     *tls.Certificate
	dnsDomains  []string
	dnsIssued   bool
	mu          sync.RWMutex
}

// NewManager creates a new SSL manager
func NewManager(cfg Config) *Manager {
	return &Manager{
		config: cfg,
	}
}

// GetTLSConfig returns TLS configuration for the server
func (m *Manager) GetTLSConfig(domains []string) (*tls.Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if !m.config.Enabled {
		return nil, nil
	}

	if m.config.Cert != "" || m.config.Key != "" {
		if m.config.Cert == "" || m.config.Key == "" {
			return nil, fmt.Errorf("both manual certificate and key paths are required")
		}
		certificate, err := tls.LoadX509KeyPair(m.config.Cert, m.config.Key)
		if err != nil {
			return nil, fmt.Errorf("failed to load configured certificate: %w", err)
		}
		return &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: m.minVersion()}, nil
	}
	// Check for existing certificates first (e.g., from /etc/letsencrypt/live)
	if cert, key := m.findExistingCerts(domains); cert != "" && key != "" {
		log.Printf("Using existing certificate: %s", cert)
		tlsCert, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("failed to load certificate: %w", err)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			MinVersion:   m.minVersion(),
		}, nil
	}

	// Use Let's Encrypt if enabled
	if m.config.LetsEncrypt.Enabled {
		return m.getLetsEncryptTLSConfig(domains)
	}

	// Check for manual certificates
	if cert, key := m.findManualCerts(domains); cert != "" && key != "" {
		log.Printf("Using manual certificate: %s", cert)
		tlsCert, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return nil, fmt.Errorf("failed to load certificate: %w", err)
		}
		return &tls.Config{
			Certificates: []tls.Certificate{tlsCert},
			MinVersion:   m.minVersion(),
		}, nil
	}

	return nil, fmt.Errorf("no certificates available and Let's Encrypt not enabled")
}

func (m *Manager) minVersion() uint16 {
	if m.config.MinVersion >= tls.VersionTLS12 {
		return m.config.MinVersion
	}
	return tls.VersionTLS12
}

// getLetsEncryptTLSConfig configures autocert for Let's Encrypt
func (m *Manager) getLetsEncryptTLSConfig(domains []string) (*tls.Config, error) {
	if ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
		if err := m.ValidateDNSProvider(); err != nil {
			return nil, err
		}
		issued, renewed, err := m.ensureDNSCertificate(context.Background(), domains, false)
		if err != nil {
			return nil, err
		}
		m.dnsCert = &issued
		m.dnsDomains = append([]string(nil), domains...)
		m.dnsIssued = renewed
		return &tls.Config{
			MinVersion: m.minVersion(),
			GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
				m.mu.RLock()
				defer m.mu.RUnlock()
				if hello == nil || !hostMatchesConfiguredDomains(hello.ServerName, m.dnsDomains) {
					return nil, errors.New("TLS server name is outside the configured certificate domains")
				}
				if m.dnsCert == nil {
					return nil, errors.New("DNS-01 certificate is unavailable")
				}
				return m.dnsCert, nil
			},
		}, nil
	}
	cacheDir := filepath.Join(m.config.CertPath, "autocert")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create cert cache dir: %w", err)
	}

	m.certManager = &autocert.Manager{
		Prompt:     autocert.AcceptTOS,
		HostPolicy: autocert.HostWhitelist(domains...),
		Cache:      autocert.DirCache(cacheDir),
		Email:      m.config.LetsEncrypt.Email,
	}
	if m.config.LetsEncrypt.Staging {
		m.certManager.Client = &xacme.Client{DirectoryURL: "https://acme-staging-v02.api.letsencrypt.org/directory"}
	}

	return m.certManager.TLSConfig(), nil
}

// DNSCertificateIssued reports whether this manager issued or renewed a DNS-01
// certificate during the current process lifetime.
func (m *Manager) DNSCertificateIssued() bool {
	if m == nil {
		return false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.dnsIssued
}

func (m *Manager) ensureDNSCertificate(ctx context.Context, domains []string, forceRenew bool) (tls.Certificate, bool, error) {
	if m == nil || len(domains) == 0 {
		return tls.Certificate{}, false, errors.New("DNS-01 certificate domains are required")
	}
	if err := m.ValidateDNSProvider(); err != nil {
		return tls.Certificate{}, false, err
	}
	cleanDomains := make([]string, 0, len(domains))
	seen := make(map[string]struct{}, len(domains))
	for _, domain := range domains {
		domain = strings.TrimSuffix(strings.TrimSpace(domain), ".")
		if domain == "" {
			return tls.Certificate{}, false, errors.New("DNS-01 certificate contains an empty domain")
		}
		key := strings.ToLower(domain)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		cleanDomains = append(cleanDomains, domain)
	}
	sort.Slice(cleanDomains, func(i, j int) bool { return strings.ToLower(cleanDomains[i]) < strings.ToLower(cleanDomains[j]) })
	certPath, keyPath, accountPath, err := m.dnsCertificatePaths()
	if err != nil {
		return tls.Certificate{}, false, err
	}
	if !forceRenew {
		cached, loadErr := loadCachedDNSCertificate(certPath, keyPath)
		if loadErr == nil {
			setCertificateLeaf(&cached)
			if cached.Leaf != nil && cached.Leaf.NotAfter.After(time.Now().Add(dnsRenewBefore)) && certificateCoversDomains(cached.Leaf, cleanDomains) {
				return cached, false, nil
			}
		} else if !errors.Is(loadErr, os.ErrNotExist) {
			log.Printf("ERROR cached DNS-01 certificate is invalid; requesting a replacement")
		}
	}
	if err := ctx.Err(); err != nil {
		return tls.Certificate{}, false, err
	}
	account, err := loadOrCreateDNSACMEUser(accountPath, m.config.LetsEncrypt.Email)
	if err != nil {
		return tls.Certificate{}, false, err
	}
	clientConfig := legoclient.NewConfig(account)
	if m.config.LetsEncrypt.Staging {
		clientConfig.CADirURL = "https://acme-staging-v02.api.letsencrypt.org/directory"
	}
	clientConfig.Certificate.Timeout = 10 * time.Minute
	if err := saveDNSACMEUser(accountPath, account); err != nil {
		return tls.Certificate{}, false, fmt.Errorf("save DNS-01 ACME account: %w", err)
	}
	client, err := legoclient.NewClient(clientConfig)
	if err != nil {
		return tls.Certificate{}, false, fmt.Errorf("initialize DNS-01 ACME client: %w", err)
	}
	if err := ConfigureDNS01Challenge(client, m.config.LetsEncrypt.DNSProviderType, m.config.LetsEncrypt.DNSCredentials); err != nil {
		return tls.Certificate{}, false, err
	}
	if account.Registration == nil {
		registrationInfo, registerErr := client.Registration.Register(ctx, registration.RegisterOptions{TermsOfServiceAgreed: true})
		if registerErr != nil {
			return tls.Certificate{}, false, sanitizeACMEError(registerErr, m.config.LetsEncrypt.DNSCredentials)
		}
		account.Registration = registrationInfo
		if err := saveDNSACMEUser(accountPath, account); err != nil {
			return tls.Certificate{}, false, err
		}
	}
	resource, err := client.Certificate.Obtain(ctx, certificate.ObtainRequest{Domains: cleanDomains, Bundle: true, KeyType: certcrypto.EC256})
	if err != nil {
		return tls.Certificate{}, false, sanitizeACMEError(err, m.config.LetsEncrypt.DNSCredentials)
	}
	issued, err := tls.X509KeyPair(resource.Certificate, resource.PrivateKey)
	if err != nil {
		return tls.Certificate{}, false, fmt.Errorf("parse issued DNS-01 certificate: %w", err)
	}
	setCertificateLeaf(&issued)
	if issued.Leaf == nil || !certificateCoversDomains(issued.Leaf, cleanDomains) {
		return tls.Certificate{}, false, errors.New("issued DNS-01 certificate does not cover every configured domain")
	}
	if err := writeSecureAtomic(keyPath, resource.PrivateKey); err != nil {
		return tls.Certificate{}, false, fmt.Errorf("save issued DNS-01 private key: %w", err)
	}
	if err := writeSecureAtomic(certPath, resource.Certificate); err != nil {
		return tls.Certificate{}, false, fmt.Errorf("save issued DNS-01 certificate: %w", err)
	}
	return issued, true, nil
}

func (m *Manager) dnsCertificatePaths() (certPath, keyPath, accountPath string, err error) {
	directory := strings.TrimSpace(m.config.CertPath)
	if directory == "" {
		return "", "", "", errors.New("DNS-01 certificate directory is required")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return "", "", "", fmt.Errorf("create DNS-01 certificate directory: %w", err)
	}
	info, err := os.Lstat(directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", "", "", errors.New("DNS-01 certificate directory must be a real directory")
	}
	if err := os.Chmod(directory, 0700); err != nil {
		return "", "", "", fmt.Errorf("secure DNS-01 certificate directory: %w", err)
	}
	suffix := ""
	if m.config.LetsEncrypt.Staging {
		suffix = "-staging"
	}
	return filepath.Join(directory, "dns01"+suffix+".crt"), filepath.Join(directory, "dns01"+suffix+".key"), filepath.Join(directory, "dns01"+suffix+"-account.json"), nil
}

func loadOrCreateDNSACMEUser(path, email string) (*dnsACMEUser, error) {
	if strings.TrimSpace(email) == "" {
		return nil, errors.New("let's Encrypt account email is required")
	}
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("DNS-01 ACME account path must be a regular file")
		}
		if info.Mode().Perm() != 0600 {
			if err := os.Chmod(path, 0600); err != nil {
				return nil, fmt.Errorf("secure DNS-01 ACME account file: %w", err)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect DNS-01 ACME account: %w", err)
	}
	if raw, err := os.ReadFile(path); err == nil {
		var user dnsACMEUser
		if err := json.Unmarshal(raw, &user); err != nil {
			return nil, errors.New("DNS-01 ACME account file is invalid")
		}
		if !strings.EqualFold(strings.TrimSpace(user.Email), strings.TrimSpace(email)) {
			return nil, errors.New("DNS-01 ACME account email differs from the configured email")
		}
		block, _ := pem.Decode([]byte(user.KeyPEM))
		if block == nil {
			return nil, errors.New("DNS-01 ACME account key is invalid")
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, errors.New("DNS-01 ACME account key is invalid")
		}
		privateKey, ok := key.(crypto.Signer)
		if !ok {
			return nil, errors.New("DNS-01 ACME account key cannot sign requests")
		}
		user.privateKey = privateKey
		return &user, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read DNS-01 ACME account: %w", err)
	}
	privateKey, err := certcrypto.GeneratePrivateKey(certcrypto.EC256)
	if err != nil {
		return nil, fmt.Errorf("generate DNS-01 ACME account key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(privateKey)
	if err != nil {
		return nil, fmt.Errorf("encode DNS-01 ACME account key: %w", err)
	}
	return &dnsACMEUser{Email: strings.TrimSpace(email), KeyPEM: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), privateKey: privateKey}, nil
}

func loadCachedDNSCertificate(certPath, keyPath string) (tls.Certificate, error) {
	for _, path := range []string{certPath, keyPath} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			return tls.Certificate{}, err
		}
		if err != nil {
			return tls.Certificate{}, err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return tls.Certificate{}, errors.New("cached DNS-01 certificate path is not a regular file")
		}
		if info.Mode().Perm() != 0600 {
			if err := os.Chmod(path, 0600); err != nil {
				return tls.Certificate{}, fmt.Errorf("secure cached DNS-01 certificate file: %w", err)
			}
		}
	}
	return tls.LoadX509KeyPair(certPath, keyPath)
}

func saveDNSACMEUser(path string, user *dnsACMEUser) error {
	if user == nil || user.privateKey == nil || strings.TrimSpace(user.Email) == "" {
		return errors.New("DNS-01 ACME account is incomplete")
	}
	content, err := json.Marshal(user)
	if err != nil {
		return fmt.Errorf("encode DNS-01 ACME account: %w", err)
	}
	return writeSecureAtomic(path, content)
}

func writeSecureAtomic(path string, content []byte) error {
	file, err := os.CreateTemp(filepath.Dir(path), ".dns01-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() { _ = os.Remove(temporary) }()
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err := file.Write(content); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporary, path); err != nil {
		return err
	}
	return nil
}

func setCertificateLeaf(certificate *tls.Certificate) {
	if certificate == nil || certificate.Leaf != nil || len(certificate.Certificate) == 0 {
		return
	}
	leaf, err := x509.ParseCertificate(certificate.Certificate[0])
	if err == nil {
		certificate.Leaf = leaf
	}
}

func certificateCoversDomains(certificate *x509.Certificate, domains []string) bool {
	if certificate == nil {
		return false
	}
	for _, domain := range domains {
		if strings.HasPrefix(domain, "*.") {
			found := false
			for _, name := range certificate.DNSNames {
				if strings.EqualFold(name, domain) {
					found = true
					break
				}
			}
			if !found {
				return false
			}
			continue
		}
		if err := certificate.VerifyHostname(domain); err != nil {
			return false
		}
	}
	return true
}

func hostMatchesConfiguredDomains(host string, domains []string) bool {
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	for _, domain := range domains {
		if strings.HasPrefix(domain, "*.") {
			suffix := strings.TrimPrefix(strings.ToLower(domain), "*")
			prefix := strings.TrimSuffix(strings.ToLower(host), suffix)
			if strings.HasSuffix(strings.ToLower(host), suffix) && prefix != "" && !strings.Contains(prefix, ".") {
				return true
			}
		} else if strings.EqualFold(host, domain) {
			return true
		}
	}
	return false
}

func sanitizeACMEError(err error, credentials map[string]string) error {
	if err == nil {
		return nil
	}
	message := err.Error()
	for _, value := range credentials {
		if value != "" {
			message = strings.ReplaceAll(message, value, "[REDACTED]")
		}
	}
	return errors.New(message)
}

// GetHTTPHandler returns HTTP handler for ACME challenges
func (m *Manager) GetHTTPHandler(fallback http.Handler) http.Handler {
	if m.certManager != nil && ParseChallenge(m.config.LetsEncrypt.Challenge) == "http-01" {
		return m.certManager.HTTPHandler(fallback)
	}
	return fallback
}

// Renew checks managed certificates and lets autocert renew certificates inside its renewal window.
func (m *Manager) Renew(ctx context.Context, domains []string) (bool, time.Time, error) {
	if m == nil || !m.config.Enabled || !m.config.LetsEncrypt.Enabled {
		return false, time.Time{}, nil
	}
	if ParseChallenge(m.config.LetsEncrypt.Challenge) == "dns-01" {
		m.mu.Lock()
		defer m.mu.Unlock()
		issued, renewed, err := m.ensureDNSCertificate(ctx, domains, false)
		if err != nil {
			return false, time.Time{}, err
		}
		m.dnsCert = &issued
		m.dnsIssued = m.dnsIssued || renewed
		if len(m.dnsDomains) == 0 {
			m.dnsDomains = append([]string(nil), domains...)
		}
		return renewed, issued.Leaf.NotAfter, nil
	}
	if m.certManager == nil {
		return false, time.Time{}, nil
	}
	renewed := false
	var validUntil time.Time
	var failures []error
	for _, domain := range domains {
		if err := ctx.Err(); err != nil {
			return renewed, validUntil, errors.Join(append(failures, err)...)
		}
		before, err := m.certManager.GetCertificate(&tls.ClientHelloInfo{ServerName: domain})
		if err != nil {
			failures = append(failures, fmt.Errorf("check certificate for %s: %w", domain, err))
			continue
		}
		if before.Leaf != nil && before.Leaf.NotAfter.After(validUntil) {
			validUntil = before.Leaf.NotAfter
		}
		if err := ctx.Err(); err != nil {
			return renewed, validUntil, errors.Join(append(failures, err)...)
		}
		after, err := m.certManager.GetCertificate(&tls.ClientHelloInfo{ServerName: domain})
		if err != nil {
			failures = append(failures, fmt.Errorf("renew certificate for %s: %w", domain, err))
			continue
		}
		if before.Leaf == nil || after.Leaf == nil {
			continue
		}
		if after.Leaf.NotAfter.After(validUntil) {
			validUntil = after.Leaf.NotAfter
		}
		if after.Leaf.NotAfter.After(before.Leaf.NotAfter) {
			renewed = true
		}
	}
	return renewed, validUntil, errors.Join(failures...)
}

// findExistingCerts looks for existing certificates (e.g., from certbot)
func (m *Manager) findExistingCerts(domains []string) (certPath, keyPath string) {
	// Check /etc/letsencrypt/live first
	for _, domain := range domains {
		cert := filepath.Join("/etc/letsencrypt/live", domain, "fullchain.pem")
		key := filepath.Join("/etc/letsencrypt/live", domain, "privkey.pem")
		if fileExists(cert) && fileExists(key) {
			return cert, key
		}
	}
	return "", ""
}

// findManualCerts looks for manually placed certificates
func (m *Manager) findManualCerts(domains []string) (certPath, keyPath string) {
	// Check configured cert path
	if m.config.CertPath != "" {
		for _, domain := range domains {
			cert := filepath.Join(m.config.CertPath, domain+".crt")
			key := filepath.Join(m.config.CertPath, domain+".key")
			if fileExists(cert) && fileExists(key) {
				return cert, key
			}

			// Also try fullchain format
			cert = filepath.Join(m.config.CertPath, domain, "fullchain.pem")
			key = filepath.Join(m.config.CertPath, domain, "privkey.pem")
			if fileExists(cert) && fileExists(key) {
				return cert, key
			}
		}
	}
	return "", ""
}

// ChallengeServer handles ACME HTTP-01 challenges
type ChallengeServer struct {
	tokens map[string]string
	mu     sync.RWMutex
}

// NewChallengeServer creates a challenge server
func NewChallengeServer() *ChallengeServer {
	return &ChallengeServer{
		tokens: make(map[string]string),
	}
}

// SetToken sets a challenge token
func (cs *ChallengeServer) SetToken(token, auth string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.tokens[token] = auth
}

// ClearToken removes a challenge token
func (cs *ChallengeServer) ClearToken(token string) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	delete(cs.tokens, token)
}

// ServeHTTP handles ACME challenge requests
func (cs *ChallengeServer) ServeHTTP(w http.ResponseWriter, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, "/.well-known/acme-challenge/") {
		return false
	}

	token := strings.TrimPrefix(r.URL.Path, "/.well-known/acme-challenge/")
	cs.mu.RLock()
	auth, ok := cs.tokens[token]
	cs.mu.RUnlock()

	if !ok {
		http.NotFound(w, r)
		return true
	}

	w.Header().Set("Content-Type", "text/plain")
	_, _ = w.Write([]byte(auth))
	return true
}

// ParseChallenge parses challenge type from string
func ParseChallenge(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	switch s {
	case "http-01", "http01", "http":
		return "http-01"
	case "tls-alpn-01", "tlsalpn01", "tls-alpn", "tls":
		return "tls-alpn-01"
	case "dns-01", "dns01", "dns":
		return "dns-01"
	default:
		return "http-01"
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
