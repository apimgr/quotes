package ssl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-acme/lego/v5/acme"
	"github.com/go-acme/lego/v5/challenge"
)

type testDNSProvider struct{}

func (testDNSProvider) Present(context.Context, string, string, string) error { return nil }
func (testDNSProvider) CleanUp(context.Context, string, string, string) error { return nil }

func TestDNSProviderConstructorScopesAndRestoresEnvironment(t *testing.T) {
	const name = "QUOTES_DNS_PROVIDER_TEST_SECRET"
	t.Setenv(name, "previous-value")
	provider, err := newDNSChallengeProvider("example", map[string]string{name: "credential-value"}, func(gotName string) (challenge.Provider, error) {
		if gotName != "example" || os.Getenv(name) != "credential-value" {
			return nil, errors.New("provider did not receive scoped environment")
		}
		return testDNSProvider{}, nil
	})
	if err != nil || provider == nil {
		t.Fatalf("provider constructor = %v, %v", provider, err)
	}
	if got := os.Getenv(name); got != "previous-value" {
		t.Fatalf("environment after provider construction = %q", got)
	}
}

func TestDNSProviderConstructorRestoresUnsetEnvironmentAndRFC2136Alias(t *testing.T) {
	const name = "QUOTES_DNS_PROVIDER_UNSET_TEST_SECRET"
	_ = os.Unsetenv(name)
	t.Setenv("DNSUPDATE_TSIG_SECRET", "canonical-previous")
	provider, err := newDNSChallengeProvider("rfc2136", map[string]string{"RFC2136_TSIG_SECRET": "credential-value", name: "temporary"}, func(gotName string) (challenge.Provider, error) {
		if gotName != "dnsupdate" || os.Getenv("DNSUPDATE_TSIG_SECRET") != "credential-value" || os.Getenv(name) != "temporary" {
			return nil, errors.New("RFC 2136 alias credentials were not canonicalized")
		}
		return testDNSProvider{}, nil
	})
	if err != nil || provider == nil {
		t.Fatalf("provider constructor = %v, %v", provider, err)
	}
	if _, exists := os.LookupEnv(name); exists {
		t.Fatal("temporary environment variable remained set")
	}
	if got := os.Getenv("DNSUPDATE_TSIG_SECRET"); got != "canonical-previous" {
		t.Fatalf("canonical RFC 2136 environment variable = %q", got)
	}
}

func TestDNSProviderErrorsNeverIncludeCredentialValues(t *testing.T) {
	const credential = "do-not-leak-this-value"
	_, err := newDNSChallengeProvider("example", map[string]string{"EXAMPLE_API_TOKEN": credential}, func(string) (challenge.Provider, error) {
		return nil, fmt.Errorf("invalid credential %s", credential)
	})
	if err == nil || strings.Contains(err.Error(), credential) || !strings.Contains(err.Error(), "EXAMPLE_API_TOKEN") {
		t.Fatalf("sanitized provider error = %v", err)
	}
}

func TestLegoRFC2136ProviderConstructor(t *testing.T) {
	provider, err := NewDNSChallengeProvider("rfc2136", map[string]string{"RFC2136_NAMESERVER": "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	if provider == nil {
		t.Fatal("lego RFC 2136 provider constructor returned nil")
	}
}

func TestDNSACMEAccountPersistsKeyAndRegistration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	account, err := loadOrCreateDNSACMEUser(path, "security@example.test")
	if err != nil {
		t.Fatal(err)
	}
	account.Registration = &acme.ExtendedAccount{Location: "https://acme.example.test/account/1"}
	if err := saveDNSACMEUser(path, account); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("ACME account file mode = %v, %v", info, err)
	}
	reloaded, err := loadOrCreateDNSACMEUser(path, account.Email)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.GetPrivateKey() == nil || reloaded.GetRegistration() == nil || reloaded.GetRegistration().Location != account.Registration.Location {
		t.Fatalf("reloaded ACME account = %+v", reloaded)
	}
}

func TestDNSCertificatePathsAndSecureCache(t *testing.T) {
	directory := filepath.Join(t.TempDir(), "certificates")
	manager := NewManager(Config{CertPath: directory, LetsEncrypt: LetsEncryptConfig{Staging: true}})
	certPath, keyPath, accountPath, err := manager.dnsCertificatePaths()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(certPath) != "dns01-staging.crt" || filepath.Base(keyPath) != "dns01-staging.key" || filepath.Base(accountPath) != "dns01-staging-account.json" {
		t.Fatalf("DNS staging paths = %q, %q, %q", certPath, keyPath, accountPath)
	}
	if info, err := os.Stat(directory); err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("DNS certificate directory permissions = %v, %v", info, err)
	}
	if err := writeSecureAtomic(accountPath, []byte("account")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(accountPath); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("DNS account permissions = %v, %v", info, err)
	}
	if _, err := loadCachedDNSCertificate(certPath, keyPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing DNS certificate error = %v", err)
	}
	if _, _, _, err := NewManager(Config{}).dnsCertificatePaths(); err == nil {
		t.Fatal("DNS paths accepted an empty certificate directory")
	}
}

func TestDNSACMEAccountRejectsInvalidState(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "account.json")
	if _, err := loadOrCreateDNSACMEUser(path, " "); err == nil {
		t.Fatal("empty ACME email was accepted")
	}
	if err := os.WriteFile(path, []byte("not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateDNSACMEUser(path, "security@example.test"); err == nil {
		t.Fatal("malformed ACME account was accepted")
	}
	account, err := loadOrCreateDNSACMEUser(filepath.Join(directory, "valid.json"), "security@example.test")
	if err != nil {
		t.Fatal(err)
	}
	if err := saveDNSACMEUser(path, account); err != nil {
		t.Fatal(err)
	}
	if _, err := loadOrCreateDNSACMEUser(path, "different@example.test"); err == nil {
		t.Fatal("ACME account email mismatch was accepted")
	}
}

func TestCertificateCoverageAndErrorSanitization(t *testing.T) {
	certificate := &x509.Certificate{DNSNames: []string{"example.test", "*.wild.example.test"}}
	if !certificateCoversDomains(certificate, []string{"example.test", "*.wild.example.test"}) {
		t.Fatal("certificate names did not cover matching domains")
	}
	for _, domains := range [][]string{{"missing.example.test"}, {"a.deep.wild.example.test"}, {"*.other.example.test"}} {
		if certificateCoversDomains(certificate, domains) {
			t.Errorf("certificate unexpectedly covered %v", domains)
		}
	}
	if certificateCoversDomains(nil, []string{"example.test"}) {
		t.Fatal("nil certificate covered a domain")
	}
	const secret = "private-dns-token"
	if got := sanitizeACMEError(fmt.Errorf("provider rejected %s", secret), map[string]string{"TOKEN": secret}).Error(); strings.Contains(got, secret) || !strings.Contains(got, "[REDACTED]") {
		t.Fatalf("ACME error leaked a credential: %s", got)
	}
	if sanitizeACMEError(nil, nil) != nil {
		t.Fatal("nil ACME error did not remain nil")
	}
}

func TestSetCertificateLeaf(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	certificate := fixture.TLS.Certificates[0]
	setCertificateLeaf(&certificate)
	if certificate.Leaf == nil || len(certificate.Leaf.DNSNames) == 0 {
		t.Fatal("certificate leaf was not populated")
	}
	setCertificateLeaf(nil)
	setCertificateLeaf(&tls.Certificate{})
}

func TestDNSHostWildcardMatchesSingleLabel(t *testing.T) {
	domains := []string{"*.example.test"}
	if !hostMatchesConfiguredDomains("api.example.test", domains) {
		t.Fatal("single-label wildcard host was rejected")
	}
	if hostMatchesConfiguredDomains("deep.api.example.test", domains) {
		t.Fatal("multi-label hostname matched a single-label wildcard")
	}
}

func TestTLSConfigurationAndCertificates(t *testing.T) {
	if cfg, err := NewManager(Config{}).GetTLSConfig([]string{"example.test"}); err != nil || cfg != nil {
		t.Fatalf("disabled TLS = %v, %v", cfg, err)
	}
	manager := NewManager(Config{Enabled: true, CertPath: t.TempDir()})
	if _, err := manager.GetTLSConfig([]string{"example.test"}); err == nil {
		t.Fatal("missing certificates accepted")
	}
	if _, err := manager.GetTLSConfig([]string{"example.test"}); err == nil {
		t.Fatal("missing certificates accepted twice")
	}
	if got := manager.GetHTTPHandler(http.NotFoundHandler()); got == nil {
		t.Fatal("fallback handler missing")
	}
	if _, err := manager.getLetsEncryptTLSConfig([]string{"example.test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := filepath.Abs(filepath.Join(manager.config.CertPath, "autocert")); err != nil {
		t.Fatal(err)
	}
}

func TestConfiguredManualCertificateIsLoadedWithMinimumVersion(t *testing.T) {
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	certificate := fixture.TLS.Certificates[0]
	privateKey, err := x509.MarshalPKCS8PrivateKey(certificate.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	directory := t.TempDir()
	certPath := filepath.Join(directory, "server.crt")
	keyPath := filepath.Join(directory, "server.key")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificate.Certificate[0]}), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}), 0600); err != nil {
		t.Fatal(err)
	}
	manager := NewManager(Config{Enabled: true, Cert: certPath, Key: keyPath, MinVersion: tls.VersionTLS13})
	config, err := manager.GetTLSConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if config.MinVersion != tls.VersionTLS13 || len(config.Certificates) != 1 {
		t.Fatalf("TLS configuration = %#v", config)
	}
}

func TestChallengeServer(t *testing.T) {
	server := NewChallengeServer()
	request := httptest.NewRequest(http.MethodGet, "/unrelated", nil)
	recorder := httptest.NewRecorder()
	if server.ServeHTTP(recorder, request) {
		t.Fatal("handled a non-challenge request")
	}
	request = httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/missing", nil)
	if !server.ServeHTTP(recorder, request) || recorder.Code != http.StatusNotFound {
		t.Fatal("missing token was not rejected")
	}
	server.SetToken("token", "proof")
	request = httptest.NewRequest(http.MethodGet, "/.well-known/acme-challenge/token", nil)
	recorder = httptest.NewRecorder()
	if !server.ServeHTTP(recorder, request) || recorder.Body.String() != "proof" || recorder.Header().Get("Content-Type") != "text/plain" {
		t.Fatal("challenge response mismatch")
	}
	server.ClearToken("token")
	if _, ok := server.tokens["token"]; ok {
		t.Fatal("ClearToken retained token")
	}
}

func TestParseChallenge(t *testing.T) {
	for input, want := range map[string]string{"http": "http-01", "HTTP01": "http-01", " tls ": "tls-alpn-01", "tls-alpn-01": "tls-alpn-01", "dns": "dns-01", "dns01": "dns-01", "unknown": "http-01"} {
		if got := ParseChallenge(input); got != want {
			t.Errorf("ParseChallenge(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestLetsEncryptStagingUsesStagingDirectory(t *testing.T) {
	manager := NewManager(Config{Enabled: true, CertPath: t.TempDir(), LetsEncrypt: LetsEncryptConfig{Enabled: true, Staging: true}})
	if _, err := manager.GetTLSConfig([]string{"example.test"}); err != nil {
		t.Fatal(err)
	}
	if manager.certManager == nil || manager.certManager.Client == nil || manager.certManager.Client.DirectoryURL != "https://acme-staging-v02.api.letsencrypt.org/directory" {
		t.Fatalf("ACME staging client = %#v", manager.certManager)
	}
}
