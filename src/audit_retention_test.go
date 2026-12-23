package main

import (
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func TestAuditMirrorRetention(t *testing.T) {
	tests := []struct {
		name       string
		logging    config.LoggingConfig
		compliance config.ComplianceConfig
		wantDays   int
		wantKeep   bool
	}{
		{name: "default", wantDays: 90, wantKeep: true},
		{name: "default keep", logging: config.LoggingConfig{Defaults: config.LogPolicyConfig{Keep: "none"}}, wantDays: 90, wantKeep: true},
		{name: "file count", logging: config.LoggingConfig{Audit: config.LogKindConfig{Keep: "12"}}, wantDays: 90, wantKeep: true},
		{name: "age override", logging: config.LoggingConfig{Defaults: config.LogPolicyConfig{Keep: "90d"}, Audit: config.LogKindConfig{Keep: "30d"}}, wantDays: 30, wantKeep: true},
		{name: "weeks", logging: config.LoggingConfig{Audit: config.LogKindConfig{Keep: "2w"}}, wantDays: 14, wantKeep: true},
		{name: "months", logging: config.LoggingConfig{Audit: config.LogKindConfig{Keep: "12m"}}, wantDays: 360, wantKeep: true},
		{name: "GDPR minimum", logging: config.LoggingConfig{Audit: config.LogKindConfig{Keep: "30d"}}, compliance: config.ComplianceConfig{GDPR: true}, wantDays: 365, wantKeep: true},
		{name: "ISO minimum", compliance: config.ComplianceConfig{ISO27001: true}, wantDays: 3 * 365, wantKeep: true},
		{name: "HIPAA minimum", compliance: config.ComplianceConfig{HIPAA: true}, wantDays: 6 * 365, wantKeep: true},
		{name: "forever", logging: config.LoggingConfig{Audit: config.LogKindConfig{Keep: "forever"}}, compliance: config.ComplianceConfig{HIPAA: true}, wantKeep: false},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, keep := auditMirrorRetention(test.logging, test.compliance)
			if keep != test.wantKeep {
				t.Fatalf("keep mirror = %t, want %t", keep, test.wantKeep)
			}
			if want := time.Duration(test.wantDays) * 24 * time.Hour; got != want {
				t.Fatalf("retention = %s, want %s", got, want)
			}
		})
	}
}
