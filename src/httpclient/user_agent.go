package httpclient

import (
	"net/http"
	"strings"
	"sync/atomic"
)

var (
	serverUserAgent  atomic.Value
	defaultTransport http.RoundTripper
)

func init() {
	serverUserAgent.Store("quotes/devel")
}

// ConfigureServerUserAgent sets the exact User-Agent used by server outbound requests.
func ConfigureServerUserAgent(projectName, version string) {
	projectName = strings.TrimSpace(projectName)
	version = strings.TrimSpace(version)
	if projectName == "" {
		projectName = "quotes"
	}
	if version == "" {
		version = "devel"
	}
	serverUserAgent.Store(projectName + "/" + version)
}

// InstallServerUserAgent configures the version and wraps the process default transport once.
func InstallServerUserAgent(projectName, version string) {
	ConfigureServerUserAgent(projectName, version)
	if defaultTransport == nil {
		defaultTransport = http.DefaultTransport
		http.DefaultTransport = WrapServerTransport(defaultTransport)
	}
}

// CloneDefaultTransport returns a configurable clone of the underlying default HTTP transport.
func CloneDefaultTransport() *http.Transport {
	base := defaultTransport
	if base == nil {
		base = http.DefaultTransport
	}
	if wrapped, ok := base.(serverUserAgentTransport); ok {
		base = wrapped.next
	}
	if transport, ok := base.(*http.Transport); ok {
		return transport.Clone()
	}
	return &http.Transport{}
}

// WrapServerTransport applies the configured server User-Agent to every request.
func WrapServerTransport(next http.RoundTripper) http.RoundTripper {
	if next == nil {
		next = http.DefaultTransport
	}
	return serverUserAgentTransport{next: next}
}

type serverUserAgentTransport struct {
	next http.RoundTripper
}

func (transport serverUserAgentTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	cloned := request.Clone(request.Context())
	cloned.Header = request.Header.Clone()
	cloned.Header.Set("User-Agent", serverUserAgent.Load().(string))
	return transport.next.RoundTrip(cloned)
}
