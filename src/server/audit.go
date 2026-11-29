package server

import (
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/apimgr/quotes/src/logging"
)

type requestLoggerContextKey struct{}

func requestLogger(r *http.Request) *logging.Logger {
	logger, _ := r.Context().Value(requestLoggerContextKey{}).(*logging.Logger)
	return logger
}

func auditRequest(r *http.Request, record logging.AuditRecord) {
	logger := requestLogger(r)
	if logger == nil {
		return
	}
	if record.Actor.IP == "" && record.Actor.Type != "system" {
		record.Actor.IP = clientIP(r)
	}
	if record.Source == "" {
		record.Source = "web"
		if strings.HasPrefix(r.URL.Path, "/api/") {
			record.Source = "api"
		}
	}
	if err := logger.Audit(record); err != nil {
		_ = logger.Log(logging.KindError, logging.Event{Level: "error", Message: "audit event write failed", Fields: map[string]any{"event": record.Event, "error": err.Error()}})
	}
}

func auditTokenRequest(r *http.Request, event, ownerID string, tokenID string, prefix, source, actorType string) {
	details := map[string]any{}
	if ownerID != "" {
		details["owner_id"] = ownerID
	}
	if prefix != "" {
		details["prefix"] = prefix
	}
	if event == "token.created" {
		details["source"] = "issue"
	}
	auditRequest(r, logging.AuditRecord{
		Event: event, Category: "authentication", Severity: "info",
		Actor:   logging.Actor{Type: actorType, ID: ownerID},
		Target:  &logging.Target{Type: "owner_token", ID: tokenID},
		Details: details, Source: source, Result: "success",
	})
}

func auditOwnerRevocation(r *http.Request, ownerID string, tokenID string, prefix, source string, tokens, resources int) {
	details := map[string]any{
		"owner_id":  ownerID,
		"prefix":    prefix,
		"scope":     "owner",
		"tokens":    tokens,
		"resources": resources,
		"source":    source,
	}
	auditRequest(r, logging.AuditRecord{
		Event: "token.revoked", Category: "authentication", Severity: "info",
		Actor:   logging.Actor{Type: "owner", ID: ownerID},
		Target:  &logging.Target{Type: "owner_token", ID: tokenID},
		Details: details, Source: source, Result: "success",
	})
}

func auditSecurityReport(r *http.Request, trackingID string, notified bool, severity, component string) {
	logger := requestLogger(r)
	if logger == nil {
		return
	}
	fields := map[string]any{
		"event": "security.report_received", "tracking_id": trackingID,
		"notified": notified, "severity": severity,
		"affected_component": strings.TrimSpace(component),
	}
	if err := logger.Log(logging.KindSecurity, logging.Event{
		Level: "info", Message: "security.report_received", Fields: fields,
	}); err != nil {
		_ = logger.Log(logging.KindError, logging.Event{Level: "error", Message: "security report audit write failed", Fields: map[string]any{"error": err.Error()}})
	}
}

func tokenPrefix(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 8 {
		return value[:8]
	}
	return value
}

func anonymizedAuditIP(value string) string {
	if value == "tor" || strings.HasPrefix(value, "tor:") {
		return value
	}
	address, err := netip.ParseAddr(strings.TrimSpace(value))
	if err != nil {
		host, _, splitErr := net.SplitHostPort(value)
		if splitErr != nil {
			return ""
		}
		address, err = netip.ParseAddr(host)
		if err != nil {
			return ""
		}
	}
	if address.Is4() {
		bytes := address.As4()
		bytes[3] = 0
		return netip.AddrFrom4(bytes).String()
	}
	if address.Is4In6() {
		return anonymizedAuditIP(address.Unmap().String())
	}
	bytes := address.As16()
	for index := 6; index < len(bytes); index++ {
		bytes[index] = 0
	}
	return netip.AddrFrom16(bytes).String()
}
