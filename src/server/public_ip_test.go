package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

type publicIPRoundTripFunc func(*http.Request) (*http.Response, error)

func (roundTrip publicIPRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

func TestLookupPublicIPSkipsInvalidResponsesAndChecksFamily(t *testing.T) {
	responses := []struct {
		status int
		body   string
	}{
		{status: http.StatusForbidden, body: "denied"},
		{status: http.StatusOK, body: "10.0.0.1\n"},
		{status: http.StatusOK, body: "203.0.113.8\n"},
	}
	index := 0
	client := &http.Client{Transport: publicIPRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			t.Fatalf("outbound method = %q", request.Method)
		}
		response := responses[index]
		index++
		return &http.Response{StatusCode: response.status, Body: io.NopCloser(strings.NewReader(response.body)), Header: make(http.Header)}, nil
	})}
	got := lookupPublicIPWithClient(context.Background(), client, "tcp4", []string{"https://one.example", "https://two.example", "https://three.example"})
	if got != "203.0.113.8" || index != 3 {
		t.Fatalf("IPv4 lookup = %q after %d requests", got, index)
	}

	ipv6Client := &http.Client{Transport: publicIPRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("203.0.113.8")), Header: make(http.Header)}, nil
	})}
	if got := lookupPublicIPWithClient(context.Background(), ipv6Client, "tcp6", []string{"https://one.example"}); got != "" {
		t.Fatalf("IPv6 lookup accepted IPv4 address %q", got)
	}
}
