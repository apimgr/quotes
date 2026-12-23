package httpclient

import (
	"net/http"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestWrapServerTransportSetsExactVersionedUserAgent(t *testing.T) {
	ConfigureServerUserAgent("quotes", "1.2.3")
	t.Cleanup(func() { ConfigureServerUserAgent("quotes", "devel") })
	called := false
	transport := WrapServerTransport(roundTripFunc(func(request *http.Request) (*http.Response, error) {
		called = true
		if got := request.Header.Get("User-Agent"); got != "quotes/1.2.3" {
			t.Fatalf("User-Agent = %q", got)
		}
		if got := request.Header.Get("X-Request-ID"); got != "request-id" {
			t.Fatalf("unrelated header = %q", got)
		}
		return nil, nil
	}))
	request, err := http.NewRequest(http.MethodGet, "https://example.com", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("User-Agent", "caller/1")
	request.Header.Set("X-Request-ID", "request-id")
	if _, err := transport.RoundTrip(request); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("wrapped transport was not called")
	}
	if got := request.Header.Get("User-Agent"); got != "caller/1" {
		t.Fatalf("original request was mutated: User-Agent = %q", got)
	}
}
