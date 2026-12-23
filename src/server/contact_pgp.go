package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/httpclient"
	"github.com/apimgr/quotes/src/securitypgp"
)

type projectReportEncryptor struct {
	manager *securitypgp.Manager
}

func (encryptor projectReportEncryptor) Encrypt(_ context.Context, plaintext []byte, _ string) ([]byte, error) {
	if encryptor.manager == nil {
		return nil, errors.New("project security PGP key is unavailable")
	}
	return encryptor.manager.EncryptReport(plaintext, time.Now())
}

type researcherReportEncryptor struct{}

func (researcherReportEncryptor) Encrypt(ctx context.Context, plaintext []byte, armoredPublicKey string) ([]byte, error) {
	if armoredPublicKey == "" {
		return nil, errors.New("researcher PGP public key is empty")
	}
	if strings.HasPrefix(armoredPublicKey, "https://") {
		var err error
		armoredPublicKey, err = fetchResearcherPublicKey(ctx, armoredPublicKey)
		if err != nil {
			return nil, err
		}
	}
	return securitypgp.EncryptToPublicKey([]byte(armoredPublicKey), plaintext, time.Now())
}

func fetchResearcherPublicKey(ctx context.Context, address string) (string, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return "", errors.New("researcher PGP URL must be an HTTPS URL without credentials or a fragment")
	}
	port := parsed.Port()
	if port == "" {
		port = "443"
	}
	resolved, err := net.DefaultResolver.LookupIP(ctx, "ip", parsed.Hostname())
	if err != nil || len(resolved) == 0 {
		return "", errors.New("researcher PGP URL host did not resolve")
	}
	for _, address := range resolved {
		if address.IsPrivate() || address.IsLoopback() || address.IsLinkLocalUnicast() || address.IsLinkLocalMulticast() || address.IsUnspecified() || address.IsMulticast() {
			return "", errors.New("researcher PGP URL host resolves to a non-public address")
		}
	}
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := httpclient.CloneDefaultTransport()
	transport.DialContext = func(dialContext context.Context, network, target string) (net.Conn, error) {
		host, requestedPort, err := net.SplitHostPort(target)
		if err != nil || !strings.EqualFold(host, parsed.Hostname()) || requestedPort != port {
			return nil, errors.New("researcher PGP URL attempted an unexpected connection")
		}
		return dialer.DialContext(dialContext, network, net.JoinHostPort(resolved[0].String(), port))
	}
	client := &http.Client{Transport: httpclient.WrapServerTransport(transport), Timeout: 8 * time.Second, CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", fmt.Errorf("fetch researcher PGP key: %w", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("researcher PGP key returned HTTP %d", response.StatusCode)
	}
	content, err := io.ReadAll(io.LimitReader(response.Body, (64<<10)+1))
	if err != nil || len(content) > 64<<10 {
		return "", errors.New("researcher PGP key exceeds the 64 KiB limit or could not be read")
	}
	return string(content), nil
}
