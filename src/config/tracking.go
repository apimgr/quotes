package config

import (
	"fmt"
	"log"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var (
	googleIDPattern = regexp.MustCompile(`^(UA-\d+-\d+|G-[A-Z0-9]+)$`)
	domainPattern   = regexp.MustCompile(`^(?i)([a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)
	uuidPattern     = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
)

func validateTracking(cfg TrackingConfig) error {
	id := strings.TrimSpace(cfg.ID)
	base := strings.TrimSpace(cfg.URL)
	validURL := func(required bool) bool {
		if base == "" {
			return !required
		}
		parsed, err := url.Parse(base)
		return err == nil && strings.EqualFold(parsed.Scheme, "https") && parsed.Host != "" && parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Type)) {
	case "", "none":
		return nil
	case "google":
		if !googleIDPattern.MatchString(id) {
			return fmt.Errorf("invalid Google Analytics ID format")
		}
	case "matomo", "piwik":
		if _, err := strconv.Atoi(id); err != nil {
			return fmt.Errorf("site ID must be an integer")
		}
		if !validURL(true) {
			return fmt.Errorf("self-hosted analytics URL must be HTTPS")
		}
	case "owa":
		if id == "" || !validURL(true) {
			return fmt.Errorf("site ID and HTTPS URL are required")
		}
	case "fathom":
		if id == "" || !validURL(false) {
			return fmt.Errorf("site ID is required and URL must be HTTPS when set")
		}
	case "plausible":
		if !domainPattern.MatchString(id) || !validURL(false) {
			return fmt.Errorf("valid domain is required and URL must be HTTPS when set")
		}
	case "umami":
		if !uuidPattern.MatchString(id) || !validURL(true) {
			return fmt.Errorf("valid website UUID and HTTPS URL are required")
		}
	case "simple":
		return nil
	case "cloudflare":
		if id == "" {
			return fmt.Errorf("beacon token is required")
		}
	default:
		return fmt.Errorf("unsupported analytics provider")
	}
	return nil
}

func validateTrackingConfig(cfg *Config) {
	if err := validateTracking(cfg.Server.Tracking); err != nil {
		cfg.Server.Tracking = TrackingConfig{}
		log.Printf("WARN invalid configuration key server.tracking: %v; analytics disabled", err)
	}
}
