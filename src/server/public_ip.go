package server

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/httpclient"
)

var publicAddresses struct {
	sync.RWMutex
	ipv4 string
	ipv6 string
}

var publicIPProviders = []string{
	"https://ifcfg.us",
	"https://ifconfig.co/ip",
	"https://ifconfig.me/ip",
	"https://api.ipify.org",
	"https://icanhazip.com",
	"https://checkip.amazonaws.com",
}

// RefreshPublicIPs updates detected public addresses without making startup depend on a lookup.
func RefreshPublicIPs(ctx context.Context) error {
	type result struct {
		family string
		ip     string
	}
	results := make(chan result, 2)
	for _, family := range []string{"tcp4", "tcp6"} {
		go func(family string) {
			results <- result{family: family, ip: lookupPublicIP(ctx, family, publicIPProviders)}
		}(family)
	}
	var ipv4, ipv6 string
	for range 2 {
		item := <-results
		if item.family == "tcp4" {
			ipv4 = item.ip
		} else {
			ipv6 = item.ip
		}
	}
	if ipv6 == "" {
		ipv6, _ = publicInterfaceIPs()
	}
	publicAddresses.Lock()
	if ipv4 != "" {
		publicAddresses.ipv4 = ipv4
	}
	if ipv6 != "" {
		publicAddresses.ipv6 = ipv6
	}
	publicAddresses.Unlock()
	if ipv4 == "" && ipv6 == "" {
		return errors.New("no public IP address could be detected")
	}
	return nil
}

func publicIPAddress(family string) string {
	publicAddresses.RLock()
	defer publicAddresses.RUnlock()
	if family == "tcp6" {
		return publicAddresses.ipv6
	}
	return publicAddresses.ipv4
}

func lookupPublicIP(ctx context.Context, family string, providers []string) string {
	transport := httpclient.CloneDefaultTransport()
	dialer := &net.Dialer{Timeout: 3 * time.Second}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		return dialer.DialContext(ctx, family, address)
	}
	client := &http.Client{Transport: httpclient.WrapServerTransport(transport), Timeout: 4 * time.Second}
	return lookupPublicIPWithClient(ctx, client, family, providers)
}

func lookupPublicIPWithClient(ctx context.Context, client *http.Client, family string, providers []string) string {
	for _, endpoint := range providers {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			continue
		}
		response, err := client.Do(request)
		if err != nil {
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, 129))
		closeErr := response.Body.Close()
		if readErr != nil || closeErr != nil || response.StatusCode != http.StatusOK || len(body) > 128 {
			continue
		}
		value := strings.TrimSpace(string(body))
		ip := net.ParseIP(value)
		if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsUnspecified() || (family == "tcp4" && ip.To4() == nil) || (family == "tcp6" && ip.To4() != nil) {
			continue
		}
		return ip.String()
	}
	return ""
}
