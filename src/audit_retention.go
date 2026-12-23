package main

import (
	"strconv"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func auditMirrorRetention(logging config.LoggingConfig, compliance config.ComplianceConfig) (time.Duration, bool) {
	keep := strings.ToLower(strings.TrimSpace(logging.Audit.Keep))
	if keep == "" {
		keep = strings.ToLower(strings.TrimSpace(logging.Defaults.Keep))
	}
	if keep == "" {
		keep = "none"
	}
	if keep == "forever" {
		return 0, false
	}

	const day = 24 * time.Hour
	retention := 90 * day
	if _, err := strconv.Atoi(keep); err != nil {
		if configured, ok := auditRetentionDuration(keep); ok {
			retention = configured
		}
	}

	minimumDays := 0
	if compliance.GDPR || compliance.CCPA || compliance.SOC2 || compliance.PCIDSS {
		minimumDays = 365
	}
	if compliance.ISO27001 && minimumDays < 3*365 {
		minimumDays = 3 * 365
	}
	if compliance.HIPAA && minimumDays < 6*365 {
		minimumDays = 6 * 365
	}
	if minimum := time.Duration(minimumDays) * day; minimum > retention {
		retention = minimum
	}
	return retention, true
}

func auditRetentionDuration(value string) (time.Duration, bool) {
	if len(value) < 2 {
		return 0, false
	}
	amount, err := strconv.ParseInt(value[:len(value)-1], 10, 64)
	if err != nil || amount < 1 {
		return 0, false
	}
	unit := value[len(value)-1]
	multiplier := time.Duration(0)
	switch unit {
	case 'd':
		multiplier = 24 * time.Hour
	case 'w':
		multiplier = 7 * 24 * time.Hour
	case 'm':
		multiplier = 30 * 24 * time.Hour
	default:
		return 0, false
	}
	if amount > int64((1<<63-1)/multiplier) {
		return 0, false
	}
	return time.Duration(amount) * multiplier, true
}
