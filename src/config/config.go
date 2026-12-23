package config

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"github.com/apimgr/quotes/src/paths"
	"gopkg.in/yaml.v3"
)

// Config represents the complete server configuration
type Config struct {
	ConfigDir   ConfigDirectoryConfig `yaml:"-"`
	Server      ServerConfig          `yaml:"server"`
	CLI         CLIConfig             `yaml:"cli"`
	Data        DataConfig            `yaml:"data"`
	Web         WebConfig             `yaml:"web"`
	WebUI       WebUIConfig           `yaml:"web-ui"`
	WebRobots   WebRobotsConfig       `yaml:"web-robots"`
	WebSecurity WebSecurityConfig     `yaml:"web-security"`
}

type ConfigDirectoryConfig struct {
	Dir string `yaml:"dir"`
}

const serverConfigHeader = "# Base configuration. Files in server.d/ override it, credentials are in secrets.yml; see docs/configuration.md."

// WebConfig contains settings for generated discovery documents.
type WebConfig struct {
	LLMS     LLMSConfig            `yaml:"llms"`
	Security WebSecurityConfig     `yaml:"security"`
	Sitemap  SitemapConfig         `yaml:"sitemap"`
	CSP      CSPConfig             `yaml:"csp"`
	Reports  ReportsConfig         `yaml:"reports"`
	Headers  SecurityHeadersConfig `yaml:"headers"`
	HSTS     HSTSConfig            `yaml:"hsts"`
}

// HSTSConfig controls the transport security policy on HTTPS responses.
type HSTSConfig struct {
	Enabled           bool  `yaml:"enabled"`
	MaxAgeSeconds     int64 `yaml:"max_age_seconds"`
	IncludeSubdomains bool  `yaml:"include_subdomains"`
	Preload           bool  `yaml:"preload"`
}

// SecurityHeadersConfig contains browser-report sampling controls.
type SecurityHeadersConfig struct {
	COOP                    string              `yaml:"coop"`
	COEP                    string              `yaml:"coep"`
	CORP                    string              `yaml:"corp"`
	OriginAgentCluster      bool                `yaml:"origin_agent_cluster"`
	CrossDomainPolicies     string              `yaml:"cross_domain_policies"`
	DNSPrefetchControl      string              `yaml:"dns_prefetch_control"`
	HonorSecGPC             bool                `yaml:"honor_sec_gpc"`
	HonorDNT                bool                `yaml:"honor_dnt"`
	SecFetchValidation      bool                `yaml:"sec_fetch_validation"`
	ServerTimingInDebugOnly bool                `yaml:"server_timing_in_debug_only"`
	ClearSiteData           ClearSiteDataConfig `yaml:"clear_site_data"`
	NEL                     NELConfig           `yaml:"nel"`
}

// ClearSiteDataConfig controls browser storage clearing for security events.
type ClearSiteDataConfig struct {
	OnTokenRevocation   bool `yaml:"on_token_revocation"`
	OnConsentWithdrawal bool `yaml:"on_consent_withdrawal"`
	ExecutionContexts   bool `yaml:"execution_contexts"`
}

// NELConfig controls Network Error Logging report sampling.
type NELConfig struct {
	Enabled           bool    `yaml:"enabled"`
	MaxAgeSeconds     int64   `yaml:"max_age_seconds"`
	IncludeSubdomains bool    `yaml:"include_subdomains"`
	SampleRate        float64 `yaml:"sample_rate"`
}

// ReportsConfig controls public browser-report ingestion limits.
type ReportsConfig struct {
	RateLimitPerMinute  int `yaml:"rate_limit_per_minute"`
	RateLimitPerIPBurst int `yaml:"rate_limit_per_ip_burst"`
}

// CSPConfig controls per-directive Content Security Policy extensions.
type CSPConfig struct {
	Enabled                bool    `yaml:"enabled"`
	Mode                   string  `yaml:"mode"`
	DefaultSrcExtra        string  `yaml:"default_src_extra"`
	ScriptSrcExtra         string  `yaml:"script_src_extra"`
	StyleSrcExtra          string  `yaml:"style_src_extra"`
	ImgSrcExtra            string  `yaml:"img_src_extra"`
	FontSrcExtra           string  `yaml:"font_src_extra"`
	ConnectSrcExtra        string  `yaml:"connect_src_extra"`
	MediaSrcExtra          string  `yaml:"media_src_extra"`
	WorkerSrcExtra         string  `yaml:"worker_src_extra"`
	ManifestSrcExtra       string  `yaml:"manifest_src_extra"`
	FrameSrcExtra          string  `yaml:"frame_src_extra"`
	FrameAncestorsExtra    string  `yaml:"frame_ancestors_extra"`
	BaseURIExtra           string  `yaml:"base_uri_extra"`
	FormActionExtra        string  `yaml:"form_action_extra"`
	ObjectSrcExtra         string  `yaml:"object_src_extra"`
	DefaultSrcOverride     string  `yaml:"default_src_override"`
	ScriptSrcOverride      string  `yaml:"script_src_override"`
	StyleSrcOverride       string  `yaml:"style_src_override"`
	ImgSrcOverride         string  `yaml:"img_src_override"`
	FontSrcOverride        string  `yaml:"font_src_override"`
	ConnectSrcOverride     string  `yaml:"connect_src_override"`
	MediaSrcOverride       string  `yaml:"media_src_override"`
	WorkerSrcOverride      string  `yaml:"worker_src_override"`
	ManifestSrcOverride    string  `yaml:"manifest_src_override"`
	FrameSrcOverride       string  `yaml:"frame_src_override"`
	FrameAncestorsOverride string  `yaml:"frame_ancestors_override"`
	BaseURIOverride        string  `yaml:"base_uri_override"`
	FormActionOverride     string  `yaml:"form_action_override"`
	ObjectSrcOverride      string  `yaml:"object_src_override"`
	ReportsEnabled         bool    `yaml:"reports_enabled"`
	ReportsSampleRate      float64 `yaml:"reports_sample_rate"`
}

// SitemapConfig limits dynamically generated sitemap chunks.
type SitemapConfig struct {
	MaxURLs       int  `yaml:"max_urls"`
	IncludeImages bool `yaml:"include_images"`
}

// LLMSConfig controls optional detail in the required llms.txt document.
type LLMSConfig struct {
	IncludeEndpoints bool                `yaml:"include_endpoints"`
	IncludeSchemas   bool                `yaml:"include_schemas"`
	CustomSections   []LLMSCustomSection `yaml:"custom_sections"`
}

// LLMSCustomSection is operator supplied Markdown appended to llms.txt.
type LLMSCustomSection struct {
	Title   string `yaml:"title"`
	Content string `yaml:"content"`
}

// ServerConfig contains server-related settings
type ServerConfig struct {
	Port           string                    `yaml:"port"`
	FQDN           string                    `yaml:"fqdn"`
	Address        string                    `yaml:"address"`
	BaseURL        string                    `yaml:"baseurl"`
	PIDFile        bool                      `yaml:"pidfile"`
	Daemonize      bool                      `yaml:"daemonize"`
	Mode           string                    `yaml:"mode"`
	CSRF           CSRFConfig                `yaml:"csrf"`
	Update         UpdateConfig              `yaml:"update"`
	Tokens         TokenPolicyConfig         `yaml:"tokens"`
	TrustedProxies TrustedProxiesConfig      `yaml:"trusted_proxies"`
	Backup         BackupConfig              `yaml:"backup"`
	Restore        RestoreConfig             `yaml:"restore"`
	Compliance     ComplianceConfig          `yaml:"compliance"`
	Privacy        PrivacyConfig             `yaml:"privacy"`
	Tracking       TrackingConfig            `yaml:"tracking"`
	Branding       BrandingConfig            `yaml:"branding"`
	Pages          PagesConfig               `yaml:"pages"`
	SSL            SSLConfig                 `yaml:"ssl"`
	Metrics        MetricsConfig             `yaml:"metrics"`
	Notifications  ServerNotificationsConfig `yaml:"notifications"`
	Contact        ContactConfig             `yaml:"contact"`
	Healthz        HealthzConfig             `yaml:"healthz"`
	GeoIP          GeoIPConfig               `yaml:"geoip"`
	Tor            TorConfig                 `yaml:"tor"`
	I2P            I2PConfig                 `yaml:"i2p"`
	Scheduler      SchedulerConfig           `yaml:"scheduler"`
	Logging        LoggingConfig             `yaml:"logs"`
	RateLimit      RateLimitConfig           `yaml:"rate_limit"`
	Maintenance    MaintenanceConfig         `yaml:"maintenance"`
	I18N           I18NConfig                `yaml:"i18n"`
	Database       DatabaseConfig            `yaml:"database"`
	Cache          CacheConfig               `yaml:"cache"`
	Security       ServerSecurityConfig      `yaml:"security"`
	Token          string                    `yaml:"token"`
	EncryptionKey  []byte                    `yaml:"-"`
}

type MaintenanceConfig struct {
	SelfHealing SelfHealingConfig        `yaml:"self_healing"`
	Cleanup     MaintenanceCleanupConfig `yaml:"cleanup"`
	Notify      MaintenanceNotifyConfig  `yaml:"notify"`
}

type MaintenanceCleanupConfig struct {
	DiskThreshold    int `yaml:"disk_threshold"`
	LogRetentionDays int `yaml:"log_retention_days"`
}

type MaintenanceNotifyConfig struct {
	OnEnter bool `yaml:"on_enter"`
	OnExit  bool `yaml:"on_exit"`
}

type SelfHealingConfig struct {
	RetryInterval string `yaml:"retry_interval"`
	MaxAttempts   int    `yaml:"max_attempts"`
}

// CSRFConfig controls frontend-only double-submit validation.
type CSRFConfig struct {
	Enabled     bool     `yaml:"enabled"`
	Secure      string   `yaml:"secure"`
	ExemptPaths []string `yaml:"exempt_paths"`
}

// I18NConfig controls the default and enabled request languages.
type I18NConfig struct {
	DefaultLanguage           string   `yaml:"default_language"`
	AvailableLanguages        []string `yaml:"available_languages"`
	DefaultLanguageConfigured bool     `yaml:"-"`
}

// DatabaseConfig selects the local SQLite database or remote libSQL service.
type DatabaseConfig struct {
	Driver   string `yaml:"driver"`
	URL      string `yaml:"url"`
	Host     string `yaml:"host"`
	Port     string `yaml:"port"`
	Name     string `yaml:"name"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	SSLMode  string `yaml:"sslmode"`
	Token    string `yaml:"token"`
}

// CacheConfig configures the optional in-process or shared cache.
type CacheConfig struct {
	Type          string `yaml:"type"`
	URL           string `yaml:"url"`
	Host          string `yaml:"host"`
	Port          int    `yaml:"port"`
	Username      string `yaml:"username"`
	Password      string `yaml:"password"`
	DB            int    `yaml:"db"`
	TLS           bool   `yaml:"tls"`
	TLSSkipVerify bool   `yaml:"tls_skip_verify"`
	TLSCA         string `yaml:"tls_ca"`
	TLSCert       string `yaml:"tls_cert"`
	TLSKey        string `yaml:"tls_key"`
	PoolSize      int    `yaml:"pool_size"`
	MinIdle       int    `yaml:"min_idle"`
	Timeout       string `yaml:"timeout"`
	Prefix        string `yaml:"prefix"`
	TTL           string `yaml:"ttl"`
}

type UpdateConfig struct {
	Branch        string `yaml:"branch"`
	AutoInstall   bool   `yaml:"auto_install"`
	DeferDays     int    `yaml:"defer_days"`
	CLIMinVersion string `yaml:"cli_min_version"`
}

// CLIConfig configures the public client binary distribution surface.
type CLIConfig struct {
	BinaryDownload CLIBinaryDownloadConfig `yaml:"binary_download"`
}

// CLIBinaryDownloadConfig controls the release directory and download auth.
type CLIBinaryDownloadConfig struct {
	Dir         string `yaml:"dir"`
	RequireAuth bool   `yaml:"require_auth"`
}

type TokenPolicyConfig struct {
	MaxLinked     int    `yaml:"max_linked"`
	CookieMaxAge  string `yaml:"cookie_max_age"`
	IdlePurgeDays int    `yaml:"idle_purge_days"`
}

type TrustedProxiesConfig struct {
	Additional     []string `yaml:"additional"`
	ClientIPHeader string   `yaml:"client_ip_header"`
}

type BackupConfig struct {
	Encryption         BackupEncryptionConfig `yaml:"encryption"`
	EncryptionPassword string                 `yaml:"encryption_password"`
	Retention          BackupRetentionConfig  `yaml:"retention"`
}

type BackupEncryptionConfig struct {
	Enabled bool `yaml:"enabled"`
}

type BackupRetentionConfig struct {
	MaxBackups   int    `yaml:"max_backups"`
	KeepWeekly   int    `yaml:"keep_weekly"`
	KeepMonthly  int    `yaml:"keep_monthly"`
	KeepYearly   int    `yaml:"keep_yearly"`
	MaxTotalSize string `yaml:"max_total_size"`
}

type RestoreConfig struct {
	MaxArchiveSize  string `yaml:"max_archive_size"`
	MaxExpandedSize string `yaml:"max_expanded_size"`
	MaxFiles        int    `yaml:"max_files"`
	MaxPathLength   int    `yaml:"max_path_length"`
}

type ComplianceConfig struct {
	GDPR     bool `yaml:"gdpr"`
	CCPA     bool `yaml:"ccpa"`
	HIPAA    bool `yaml:"hipaa"`
	SOC2     bool `yaml:"soc2"`
	PCIDSS   bool `yaml:"pci_dss"`
	ISO27001 bool `yaml:"iso27001"`
	FedRAMP  bool `yaml:"fedramp"`
	LGPD     bool `yaml:"lgpd"`
	PIPEDA   bool `yaml:"pipeda"`
	APPI     bool `yaml:"appi"`
	PDPA     bool `yaml:"pdpa"`
}

type PrivacyConfig struct {
	Data       PrivacyDataConfig       `yaml:"data"`
	Retention  PrivacyRetentionConfig  `yaml:"retention"`
	Consent    PrivacyConsentConfig    `yaml:"consent"`
	Cookies    PrivacyCookiesConfig    `yaml:"cookies"`
	ThirdParty PrivacyThirdPartyConfig `yaml:"third_party"`
}

// TrackingConfig selects the optional analytics provider disclosed to visitors.
type TrackingConfig struct {
	Type string `yaml:"type"`
	ID   string `yaml:"id"`
	URL  string `yaml:"url"`
}

type PrivacyDataConfig struct {
	Sold           bool                   `yaml:"sold"`
	StoredOnServer bool                   `yaml:"stored_on_server"`
	Sharing        []PrivacySharingConfig `yaml:"sharing"`
}

type PrivacySharingConfig struct {
	Condition string `yaml:"condition"`
	When      string `yaml:"when"`
	Data      string `yaml:"data"`
}

type PrivacyRetentionConfig struct {
	Period            LocalizedTextConfig `yaml:"period"`
	ExportAvailable   bool                `yaml:"export_available"`
	DeletionAvailable bool                `yaml:"deletion_available"`
}

type PrivacyCookiesConfig struct {
	Essential   PrivacyCookieConfig          `yaml:"essential"`
	Preferences PrivacyCookieConfig          `yaml:"preferences"`
	Analytics   PrivacyAnalyticsCookieConfig `yaml:"analytics"`
}

type PrivacyCookieConfig struct {
	Enabled     bool   `yaml:"enabled"`
	Description string `yaml:"description"`
}

type PrivacyAnalyticsCookieConfig struct {
	Enabled                  bool   `yaml:"enabled"`
	Description              string `yaml:"description"`
	DescriptionSuffixNotSold string `yaml:"description_suffix_not_sold"`
	DescriptionSuffixSold    string `yaml:"description_suffix_sold"`
}

type PrivacyThirdPartyConfig struct {
	Services []PrivacyThirdPartyServiceConfig `yaml:"services"`
}

type PrivacyThirdPartyServiceConfig struct {
	Name      string `yaml:"name"`
	Purpose   string `yaml:"purpose"`
	DataSent  string `yaml:"data_sent"`
	PolicyURL string `yaml:"policy_url"`
}

type PrivacyConsentConfig struct {
	ShowUntilAcknowledged bool                 `yaml:"show_until_acknowledged"`
	Message               string               `yaml:"message"`
	MessageIfSold         string               `yaml:"message_if_sold"`
	Policy                PrivacyPolicyConfig  `yaml:"policy"`
	Buttons               PrivacyButtonsConfig `yaml:"buttons"`
	ShowPreferences       bool                 `yaml:"show_preferences"`
	PreferencesText       string               `yaml:"preferences_text"`
}

type PrivacyPolicyConfig struct {
	Text    string `yaml:"text"`
	URL     string `yaml:"url"`
	Version string `yaml:"version"`
}

type PrivacyButtonsConfig struct {
	Decline string `yaml:"decline"`
	Accept  string `yaml:"accept"`
}

type SSLConfig struct {
	Enabled     bool              `yaml:"enabled"`
	Cert        string            `yaml:"cert"`
	Key         string            `yaml:"key"`
	MinVersion  string            `yaml:"min_version"`
	LetsEncrypt LetsEncryptConfig `yaml:"letsencrypt"`
}

type LetsEncryptConfig struct {
	Enabled        bool              `yaml:"enabled"`
	Email          string            `yaml:"email"`
	Challenge      string            `yaml:"challenge"`
	Staging        bool              `yaml:"staging"`
	DNSProvider    string            `yaml:"dns_provider"`
	DNSCredentials map[string]string `yaml:"dns_credentials"`
}

type ServerSecurityConfig struct {
	EncryptionKey        string                `yaml:"encryption_key"`
	EncryptionKeyVersion int                   `yaml:"encryption_key_version"`
	Blocklists           BlocklistsConfig      `yaml:"blocklists"`
	BlockedIPs           []IPNetworkConfig     `yaml:"blocked_ips"`
	Allowlist            []IPNetworkConfig     `yaml:"allowlist"`
	AbuseDetection       AbuseDetectionConfig  `yaml:"abuse_detection"`
	Reports              SecurityReportsConfig `yaml:"reports"`
}

type IPNetworkConfig struct {
	CIDR        string `yaml:"cidr"`
	Description string `yaml:"description,omitempty"`
}

type BlocklistsConfig struct {
	Enabled       bool                    `yaml:"enabled"`
	AutoUpdate    bool                    `yaml:"auto_update"`
	Action        string                  `yaml:"action"`
	RejectMessage string                  `yaml:"reject_message"`
	LogBlocked    bool                    `yaml:"log_blocked"`
	ExtraSources  []BlocklistSourceConfig `yaml:"extra_sources"`
}

type BlocklistSourceConfig struct {
	ID      string `yaml:"id"`
	Type    string `yaml:"type"`
	URL     string `yaml:"url"`
	Enabled *bool  `yaml:"enabled"`
}

type AbuseDetectionConfig struct {
	RequestFlood RequestFloodConfig `yaml:"request_flood"`
	AutoBlockIP  bool               `yaml:"auto_block_ip"`
	AutoAlert    bool               `yaml:"auto_alert"`
}

type RequestFloodConfig struct {
	Multiplier    int    `yaml:"multiplier"`
	Window        string `yaml:"window"`
	BlockDuration string `yaml:"block_duration"`
}

type SecurityReportsConfig struct {
	RetentionDays int `yaml:"retention_days"`
}

type DataConfig struct {
	CVE   CVEConfig   `yaml:"cve"`
	Trivy TrivyConfig `yaml:"trivy"`
}

type CVEConfig struct {
	Source      string `yaml:"source"`
	FilterByCPE bool   `yaml:"filter_by_cpe"`
	APIKey      string `yaml:"api_key"`
}

type TrivyConfig struct {
	Enabled bool   `yaml:"enabled"`
	Source  string `yaml:"source"`
}

// BrandingConfig holds operator supplied page content.
type BrandingConfig struct {
	Title       string                `yaml:"title,omitempty"`
	Tagline     string                `yaml:"tagline,omitempty"`
	Description string                `yaml:"description,omitempty"`
	Content     BrandingContentConfig `yaml:"content"`
}

type BrandingContentConfig struct {
	Header  *PageContentConfig `yaml:"header,omitempty"`
	About   *PageContentConfig `yaml:"about,omitempty"`
	Privacy *PageContentConfig `yaml:"privacy,omitempty"`
	Footer  *PageContentConfig `yaml:"footer,omitempty"`
	Terms   *PageContentConfig `yaml:"terms,omitempty"`
}

// PageContentConfig stores one page body in Markdown, HTML, or plain text.
type PageContentConfig struct {
	Format string              `yaml:"format"`
	Body   LocalizedTextConfig `yaml:"body"`
}

// LocalizedTextConfig accepts a single string or language-keyed strings.
type LocalizedTextConfig struct {
	Text      string            `yaml:"-"`
	Languages map[string]string `yaml:"-"`
}

func (c *LocalizedTextConfig) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!str" {
		c.Text = node.Value
		c.Languages = nil
		return nil
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("body must be a string or language-to-string mapping")
	}
	values := make(map[string]string, len(node.Content)/2)
	seen := make(map[string]bool, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || value.Kind != yaml.ScalarNode || value.Tag != "!!str" {
			return fmt.Errorf("body language entries must map strings to strings")
		}
		if seen[key.Value] {
			return fmt.Errorf("body language key %q is duplicated", key.Value)
		}
		seen[key.Value] = true
		values[key.Value] = value.Value
	}
	c.Text = ""
	c.Languages = values
	return nil
}

func (c LocalizedTextConfig) MarshalYAML() (interface{}, error) {
	if len(c.Languages) > 0 {
		return c.Languages, nil
	}
	return c.Text, nil
}

type PagesConfig struct {
	Help    HelpPagesConfig   `yaml:"help"`
	Contact ContactPageConfig `yaml:"contact"`
}

type ContactPageConfig struct {
	CaptchaSecretKey string `yaml:"captcha_secret_key"`
}

type HelpPagesConfig struct {
	Content string `yaml:"content"`
	MCP     string `yaml:"mcp"`
}

// MetricsConfig contains metrics settings
type MetricsConfig struct {
	Enabled         bool              `yaml:"enabled"`
	Root            MetricsRootConfig `yaml:"root"`
	Auth            MetricsAuthConfig `yaml:"auth"`
	IncludeSystem   bool              `yaml:"include_system"`
	IncludeRuntime  bool              `yaml:"include_runtime"`
	Loki            MetricsLokiConfig `yaml:"loki"`
	DurationBuckets []float64         `yaml:"duration_buckets"`
	SizeBuckets     []float64         `yaml:"size_buckets"`
}

type MetricsRootConfig struct {
	Enabled bool `yaml:"enabled"`
}
type MetricsAuthConfig struct {
	AllowUnauthenticated bool              `yaml:"allow_unauthenticated"`
	Tokens               map[string]string `yaml:"tokens"`
}
type MetricsLokiConfig struct {
	MaxEntries int    `yaml:"max_entries"`
	MaxAge     string `yaml:"max_age"`
}

type ServerNotificationsConfig struct {
	WebUI   WebUINotificationsConfig  `yaml:"webui"`
	Email   EmailConfig               `yaml:"email"`
	DiskLow DiskLowNotificationConfig `yaml:"disk_low"`
}
type DiskLowNotificationConfig struct {
	ThresholdPercent int `yaml:"threshold_percent"`
}
type WebUINotificationsConfig struct {
	Position        string `yaml:"position"`
	Duration        int    `yaml:"duration"`
	WarningDuration int    `yaml:"warning_duration"`
}
type EmailConfig struct {
	SMTP    SMTPConfig      `yaml:"smtp"`
	From    EmailFromConfig `yaml:"from"`
	ReplyTo string          `yaml:"reply_to"`
}
type SMTPConfig struct {
	Host     string `yaml:"host"`
	Port     string `yaml:"port"`
	Username string `yaml:"username"`
	Password string `yaml:"password"`
	TLS      string `yaml:"tls"`
}
type EmailFromConfig struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
}

type ContactConfig struct {
	Admin    ContactRecipientConfig `yaml:"admin"`
	Security ContactRecipientConfig `yaml:"security"`
	Abuse    ContactRecipientConfig `yaml:"abuse"`
	General  ContactRecipientConfig `yaml:"general"`
	DPO      ContactRecipientConfig `yaml:"dpo"`
}
type ContactRecipientConfig struct {
	Email    string            `yaml:"email"`
	Name     string            `yaml:"name"`
	Webhooks map[string]string `yaml:"webhooks"`
}
type HealthzConfig struct {
	Root HealthzRootConfig `yaml:"root"`
}
type HealthzRootConfig struct {
	Enabled bool `yaml:"enabled"`
}

type GeoIPConfig struct {
	Enabled        bool                `yaml:"enabled"`
	DenyCountries  []string            `yaml:"deny_countries"`
	AllowCountries []string            `yaml:"allow_countries"`
	Presets        map[string][]string `yaml:"presets"`
}

type SchedulerConfig struct {
	Timezone      string                         `yaml:"timezone"`
	CatchUpWindow string                         `yaml:"catch_up_window"`
	Tasks         map[string]SchedulerTaskConfig `yaml:"-"`
}

func (config SchedulerConfig) MarshalYAML() (interface{}, error) {
	values := map[string]interface{}{
		"timezone":        config.Timezone,
		"catch_up_window": config.CatchUpWindow,
	}
	for name, task := range config.Tasks {
		values[name] = task
	}
	return values, nil
}

type TorConfig struct {
	Enabled                   bool   `yaml:"enabled"`
	Binary                    string `yaml:"binary"`
	Expose                    bool   `yaml:"expose"`
	UseNetwork                bool   `yaml:"use_network"`
	MaxCircuits               int    `yaml:"max_circuits"`
	StartupTimeout            int    `yaml:"startup_timeout"`
	CircuitTimeout            int    `yaml:"circuit_timeout"`
	BootstrapTimeout          int    `yaml:"bootstrap_timeout"`
	SafeLogging               bool   `yaml:"safe_logging"`
	MaxStreamsPerCircuit      int    `yaml:"max_streams_per_circuit"`
	CloseCircuitOnStreamLimit bool   `yaml:"close_circuit_on_stream_limit"`
	BandwidthRate             string `yaml:"bandwidth_rate"`
	BandwidthBurst            string `yaml:"bandwidth_burst"`
	MaxMonthlyBandwidth       string `yaml:"max_monthly_bandwidth"`
	NumIntroPoints            int    `yaml:"num_intro_points"`
	VirtualPort               int    `yaml:"virtual_port"`
}

type I2PConfig struct {
	Enabled          bool   `yaml:"enabled"`
	Expose           bool   `yaml:"expose"`
	Binary           string `yaml:"binary"`
	SAMAddress       string `yaml:"sam_address"`
	VirtualPort      int    `yaml:"virtual_port"`
	InboundLength    int    `yaml:"inbound_length"`
	OutboundLength   int    `yaml:"outbound_length"`
	InboundQuantity  int    `yaml:"inbound_quantity"`
	OutboundQuantity int    `yaml:"outbound_quantity"`
	SignatureType    int    `yaml:"signature_type"`
	BootstrapTimeout int    `yaml:"bootstrap_timeout"`
}

type SchedulerTaskConfig struct {
	Schedule    string `yaml:"schedule"`
	Enabled     bool   `yaml:"enabled"`
	RetryOnFail bool   `yaml:"retry_on_fail"`
	RetryDelay  string `yaml:"retry_delay"`
	Timeout     string `yaml:"timeout"`
}

// RateLimitBucketConfig controls one class of per-client sliding-window limits.
type RateLimitBucketConfig struct {
	Requests int `yaml:"requests"`
	Window   int `yaml:"window"`
}

// RateLimitConfig defines independent limits and a shared per-client ceiling.
type RateLimitConfig struct {
	Read         RateLimitBucketConfig `yaml:"read"`
	Write        RateLimitBucketConfig `yaml:"write"`
	Health       RateLimitBucketConfig `yaml:"health"`
	Strict       RateLimitBucketConfig `yaml:"strict"`
	AuthFailures RateLimitBucketConfig `yaml:"auth_failures"`
	GlobalBurst  int                   `yaml:"global_burst"`
}

// LoggingConfig contains logging settings
type LoggingConfig struct {
	Level        string          `yaml:"level"`
	Defaults     LogPolicyConfig `yaml:"defaults"`
	Access       LogKindConfig   `yaml:"access"`
	Server       LogKindConfig   `yaml:"server"`
	Error        LogKindConfig   `yaml:"error"`
	Audit        LogKindConfig   `yaml:"audit"`
	Security     LogKindConfig   `yaml:"security"`
	Debug        LogKindConfig   `yaml:"debug"`
	AccessFormat string          `yaml:"-"`
}

// LogPolicyConfig contains defaults inherited by each log kind.
type LogPolicyConfig struct {
	Custom string `yaml:"custom"`
	Rotate string `yaml:"rotate"`
	Keep   string `yaml:"keep"`
}

// LogKindConfig contains one log kind's format and rotation overrides.
type LogKindConfig struct {
	Enabled  bool   `yaml:"enabled"`
	Format   string `yaml:"format"`
	Custom   string `yaml:"custom"`
	Filename string `yaml:"filename"`
	Rotate   string `yaml:"rotate"`
	Keep     string `yaml:"keep"`
	Compress bool   `yaml:"compress"`
}

// WebUIConfig contains web UI settings
type WebUIConfig struct {
	Theme         string              `yaml:"theme"`
	Logo          string              `yaml:"logo"`
	Favicon       string              `yaml:"favicon"`
	Notifications NotificationsConfig `yaml:"notifications"`
}

// NotificationsConfig contains notification settings
type NotificationsConfig struct {
	Enabled       bool     `yaml:"enabled"`
	Announcements []string `yaml:"announcements"`
}

type WebNotificationsConfig struct {
	Enabled       bool     `yaml:"enabled"`
	Announcements []string `yaml:"announcements"`
}

// WebRobotsConfig contains robots.txt settings
type WebRobotsConfig struct {
	Allow []string `yaml:"allow"`
	Deny  []string `yaml:"deny"`
}

// WebSecurityConfig contains security settings
type WebSecurityConfig struct {
	Admin         string   `yaml:"admin"`
	CORS          string   `yaml:"cors"`
	ReportURL     string   `yaml:"report_url"`
	PublishPGPKey bool     `yaml:"publish_pgp_key"`
	Keyservers    []string `yaml:"keyservers"`
	Expires       string   `yaml:"expires"`
	Policy        string   `yaml:"policy"`
}

var (
	current              *Config
	mu                   sync.RWMutex
	configPath           string
	generatedSecretsMu   sync.RWMutex
	generatedSecretNames []string
	generatedTokenValue  string
)

// GeneratedSecretKeys reports secret names generated during the most recent load.
func GeneratedSecretKeys() []string {
	generatedSecretsMu.RLock()
	defer generatedSecretsMu.RUnlock()
	return append([]string(nil), generatedSecretNames...)
}

// TakeGeneratedOperatorTokenDisclosure returns the one-time first-start token
// value and clears it so it cannot be disclosed again by this process.
func TakeGeneratedOperatorTokenDisclosure() string {
	generatedSecretsMu.Lock()
	defer generatedSecretsMu.Unlock()
	token := generatedTokenValue
	generatedTokenValue = ""
	return token
}

// DefaultConfig returns the default configuration
func DefaultConfig() *Config {
	return &Config{
		CLI: CLIConfig{BinaryDownload: CLIBinaryDownloadConfig{Dir: "{data_dir}/cli", RequireAuth: false}},
		Server: ServerConfig{
			Port:           "",
			FQDN:           "",
			Address:        "::",
			PIDFile:        true,
			Mode:           "production",
			CSRF:           CSRFConfig{Enabled: true, Secure: "auto", ExemptPaths: []string{}},
			Update:         UpdateConfig{Branch: "stable", AutoInstall: false, DeferDays: 0, CLIMinVersion: ""},
			Tokens:         TokenPolicyConfig{MaxLinked: 25, CookieMaxAge: "1y", IdlePurgeDays: 0},
			TrustedProxies: TrustedProxiesConfig{Additional: []string{}, ClientIPHeader: "auto"},
			SSL:            SSLConfig{Enabled: false, MinVersion: "TLS1.2", LetsEncrypt: LetsEncryptConfig{Enabled: false, Challenge: "http-01"}},
			Backup:         BackupConfig{Retention: BackupRetentionConfig{MaxBackups: 1, MaxTotalSize: "10%"}},
			Restore:        RestoreConfig{MaxArchiveSize: "20GB", MaxExpandedSize: "50GB", MaxFiles: 1000000, MaxPathLength: 4096},
			Privacy: PrivacyConfig{
				Data: PrivacyDataConfig{
					StoredOnServer: true,
					Sharing:        []PrivacySharingConfig{{Condition: "email", When: "SMTP is configured for contact report delivery", Data: "Contact address and report content"}},
				},
				Retention: PrivacyRetentionConfig{Period: LocalizedTextConfig{Text: "Quote collections are embedded in the application. Browser preferences remain in the visitor's browser. Contact reports and operational logs follow the operator's retention policy."}},
				Consent: PrivacyConsentConfig{
					ShowUntilAcknowledged: true,
					Message:               "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Your data is stored on this server and is never sold.",
					MessageIfSold:         "Essential cookies keep Quotes working. With your consent, preference cookies remember this browser's display choices. Data may be shared or sold as described in the Privacy Policy.",
					Policy:                PrivacyPolicyConfig{Text: "Privacy Policy", URL: "/server/privacy", Version: "1"},
					Buttons:               PrivacyButtonsConfig{Decline: "Decline", Accept: "Allow preferences"},
					ShowPreferences:       true,
					PreferencesText:       "Manage Preferences",
				},
				Cookies: PrivacyCookiesConfig{
					Essential:   PrivacyCookieConfig{Enabled: true, Description: "Required for security and essential page behavior, including CSRF and consent state. Theme and language choices are optional preferences."},
					Preferences: PrivacyCookieConfig{Enabled: true, Description: "Remember this browser's theme and language choices after you accept the preferences category."},
					Analytics:   PrivacyAnalyticsCookieConfig{Enabled: true, Description: "No analytics cookies are set unless an analytics provider is configured and separately accepted.", DescriptionSuffixNotSold: "Analytics data is not sold.", DescriptionSuffixSold: "Analytics data may be shared or sold as described in this policy."},
				},
				ThirdParty: PrivacyThirdPartyConfig{Services: []PrivacyThirdPartyServiceConfig{}},
			},
			Metrics: MetricsConfig{
				Enabled: true, Root: MetricsRootConfig{Enabled: true},
				IncludeSystem: true, IncludeRuntime: true,
				Loki: MetricsLokiConfig{MaxEntries: 1000, MaxAge: "1h"},
			},
			Notifications: ServerNotificationsConfig{
				WebUI:   WebUINotificationsConfig{Position: "top-right", Duration: 3, WarningDuration: 5},
				Email:   EmailConfig{SMTP: SMTPConfig{Port: "587", TLS: "auto"}},
				DiskLow: DiskLowNotificationConfig{ThresholdPercent: 85},
			},
			Pages: PagesConfig{Help: HelpPagesConfig{
				Content: "# Using Quotes\n\nBrowse all collections at `/`, filter with `category` and `author`, open a quote ID, or request `/random`. The same read-only records are available through REST, GraphQL, MCP, and the `quotes` CLI.\n\n## REST examples\n\n- `GET /api/v1/quotes?category=programming` lists programming quotes.\n- `GET /api/v1/quotes/random?category=dadjokes` selects a random dad joke.\n- `GET /api/v1/quotes/1` retrieves one quote by ID.\n- `GET /api/v1/categories` lists collection counts.\n\n## GraphQL\n\nSend a read-only query to `POST /api/v1/server/graphql`, for example `{ randomQuote { id quote author category } }`.\n\n## FAQ\n\n- **Can I submit a quote?** No. Collections are distributed with application releases.\n- **Do reads require an account?** No. The public quote API is read-only and has no user accounts.\n- **Where are the API schemas?** See the [OpenAPI reference](/server/docs/swagger) and [GraphQL explorer](/server/docs/graphql).",
				MCP:     "Quotes exposes `quotes_list`, `quotes_random`, `quote_get`, and `categories_list` as read-only MCP tools for the five public collections. Ask for a quote by category or author, request a random quote, or look up a quote ID. List results are paginated; use a separate linked token for each client. The MCP endpoint exposes no resources or prompts.",
			}},
			GeoIP:     GeoIPConfig{Enabled: true, DenyCountries: []string{}, AllowCountries: []string{}, Presets: map[string][]string{}},
			Tor:       TorConfig{Expose: false, UseNetwork: false, MaxCircuits: 32, StartupTimeout: 60, CircuitTimeout: 60, BootstrapTimeout: 180, SafeLogging: true, MaxStreamsPerCircuit: 100, CloseCircuitOnStreamLimit: true, BandwidthRate: "1 MB", BandwidthBurst: "2 MB", MaxMonthlyBandwidth: "100 GB", NumIntroPoints: 3, VirtualPort: 80},
			I2P:       I2PConfig{Enabled: paths.IsRunningInContainer(), Expose: false, SAMAddress: "127.0.0.1:7656", VirtualPort: 80, InboundLength: 3, OutboundLength: 3, InboundQuantity: 5, OutboundQuantity: 5, SignatureType: 7, BootstrapTimeout: 300},
			Scheduler: defaultSchedulerConfig(),
			Logging: LoggingConfig{
				Level:    "",
				Defaults: LogPolicyConfig{Custom: "", Rotate: "weekly,50MB", Keep: "none"},
				Access:   LogKindConfig{Enabled: true, Format: "apache", Rotate: "monthly"},
				Server:   LogKindConfig{Enabled: true, Format: "text"},
				Error:    LogKindConfig{Enabled: true, Format: "text"},
				Audit:    LogKindConfig{Enabled: true, Format: "json", Rotate: "daily"},
				Security: LogKindConfig{Enabled: true, Format: "fail2ban"},
				Debug:    LogKindConfig{Enabled: false, Format: "text"},
			},
			RateLimit: RateLimitConfig{
				Read:         RateLimitBucketConfig{Requests: 120, Window: 60},
				Write:        RateLimitBucketConfig{Requests: 10, Window: 60},
				Health:       RateLimitBucketConfig{Requests: 120, Window: 60},
				Strict:       RateLimitBucketConfig{Requests: 10, Window: 900},
				AuthFailures: RateLimitBucketConfig{Requests: 5, Window: 900},
				GlobalBurst:  240,
			},
			Security: ServerSecurityConfig{
				Blocklists: BlocklistsConfig{Enabled: true, AutoUpdate: true, Action: "reject", LogBlocked: true, ExtraSources: []BlocklistSourceConfig{}},
				BlockedIPs: []IPNetworkConfig{}, Allowlist: []IPNetworkConfig{},
				AbuseDetection: AbuseDetectionConfig{RequestFlood: RequestFloodConfig{Multiplier: 10, Window: "60s", BlockDuration: "1h"}, AutoBlockIP: true, AutoAlert: true},
				Reports:        SecurityReportsConfig{RetentionDays: 365},
			},
			Maintenance: MaintenanceConfig{
				SelfHealing: SelfHealingConfig{RetryInterval: "30s", MaxAttempts: 0},
				Cleanup:     MaintenanceCleanupConfig{DiskThreshold: 90, LogRetentionDays: 7},
				Notify:      MaintenanceNotifyConfig{OnEnter: true, OnExit: true},
			},
			I18N:     defaultI18NConfig(),
			Database: DatabaseConfig{Driver: "sqlite", URL: filepath.Join(paths.GetDirectories().Database, "server.db")},
			Cache:    CacheConfig{Type: "memory", Host: "localhost", Port: 6379, TLSSkipVerify: true, PoolSize: 10, MinIdle: 2, Timeout: "5s", Prefix: "quotes:", TTL: "1h"},
		},
		WebUI: WebUIConfig{
			Theme:   "dark",
			Logo:    "",
			Favicon: "",
			Notifications: NotificationsConfig{
				Enabled:       true,
				Announcements: []string{},
			},
		},
		WebRobots: WebRobotsConfig{
			Allow: []string{"/", "/api"},
			Deny:  []string{},
		},
		Web: WebConfig{
			LLMS:     LLMSConfig{IncludeEndpoints: true, IncludeSchemas: false, CustomSections: []LLMSCustomSection{}},
			Security: WebSecurityConfig{ReportURL: "https://github.com/apimgr/quotes/security/advisories/new", PublishPGPKey: false, Keyservers: []string{"keys.openpgp.org"}},
			Sitemap:  SitemapConfig{MaxURLs: 50000, IncludeImages: false},
			CSP:      CSPConfig{Enabled: true, ReportsEnabled: true, ReportsSampleRate: 1},
			Reports:  ReportsConfig{RateLimitPerMinute: 60, RateLimitPerIPBurst: 10},
			Headers: SecurityHeadersConfig{
				COOP: "unsafe-none", COEP: "unsafe-none", CORP: "cross-origin",
				OriginAgentCluster: true, CrossDomainPolicies: "none", HonorSecGPC: true,
				SecFetchValidation: true, ServerTimingInDebugOnly: true,
				ClearSiteData: ClearSiteDataConfig{OnTokenRevocation: true, OnConsentWithdrawal: true},
				NEL:           NELConfig{Enabled: true, MaxAgeSeconds: 2592000, IncludeSubdomains: true, SampleRate: 1},
			},
			HSTS: HSTSConfig{Enabled: true, MaxAgeSeconds: 63072000, IncludeSubdomains: true, Preload: true},
		},
		Data: DataConfig{CVE: CVEConfig{Source: "https://services.nvd.nist.gov/rest/json/cves/2.0", FilterByCPE: false}, Trivy: TrivyConfig{Enabled: false, Source: "ghcr.io/aquasecurity/trivy-db:2"}},
		WebSecurity: WebSecurityConfig{
			Admin: "",
			CORS:  "*",
		},
	}
}

func defaultI18NConfig() I18NConfig {
	languages := i18n.Languages()
	available := make([]string, 0, len(languages))
	for _, language := range languages {
		available = append(available, language.Code)
	}
	return I18NConfig{DefaultLanguage: "en", AvailableLanguages: available}
}

func validateI18NConfig(cfg *Config) {
	if cfg == nil {
		return
	}
	defaults := defaultI18NConfig()
	values := cfg.Server.I18N.AvailableLanguages
	seen := make(map[string]struct{}, len(values))
	valid := len(values) >= 6
	canonical := make([]string, 0, len(values))
	for _, value := range values {
		code := i18n.Normalize(strings.TrimSpace(value))
		if code == "" {
			valid = false
			break
		}
		if _, duplicate := seen[code]; duplicate {
			valid = false
			break
		}
		seen[code] = struct{}{}
		canonical = append(canonical, code)
	}
	for _, required := range []string{"en", "es", "fr", "de", "it", "ar"} {
		if _, ok := seen[required]; !ok {
			valid = false
		}
	}
	if !valid {
		log.Printf("WARN invalid server.i18n.available_languages; using embedded locale defaults")
		cfg.Server.I18N.AvailableLanguages = defaults.AvailableLanguages
	} else {
		cfg.Server.I18N.AvailableLanguages = canonical
	}
	defaultLanguage := i18n.Normalize(strings.TrimSpace(cfg.Server.I18N.DefaultLanguage))
	if defaultLanguage == "" || !languageIncluded(cfg.Server.I18N.AvailableLanguages, defaultLanguage) {
		log.Printf("WARN invalid server.i18n.default_language; using en")
		defaultLanguage = defaults.DefaultLanguage
	}
	cfg.Server.I18N.DefaultLanguage = defaultLanguage
}

func languageIncluded(languages []string, target string) bool {
	for _, language := range languages {
		if language == target {
			return true
		}
	}
	return false
}

// AvailableLanguages returns the configured server locale codes.
func AvailableLanguages() []string {
	return append([]string(nil), Get().Server.I18N.AvailableLanguages...)
}

// LanguageEnabled reports whether a locale may be selected for a server request.
func LanguageEnabled(code string) bool {
	return languageIncluded(Get().Server.I18N.AvailableLanguages, i18n.Normalize(code))
}

// ResolveLanguage applies the configured language allowlist and default.
func ResolveLanguage(query, cookie, acceptLanguage string) string {
	settings := Get().Server.I18N
	return i18n.ResolveAvailable(query, cookie, acceptLanguage, settings.DefaultLanguage, settings.AvailableLanguages)
}

func defaultSchedulerConfig() SchedulerConfig {
	return SchedulerConfig{
		Timezone:      "America/New_York",
		CatchUpWindow: "1h",
		Tasks: map[string]SchedulerTaskConfig{
			"ssl_renewal":         {Schedule: "0 3 * * *", Enabled: true},
			"geoip_update":        {Schedule: "0 3 * * 0", Enabled: true, RetryOnFail: true, RetryDelay: "1h"},
			"cookie_key_rotation": {Schedule: "20 3 * * *", Enabled: true},
			"health_probe":        {Schedule: "@every 30s", Enabled: true},
			"public_ip_refresh":   {Schedule: "@every 12h", Enabled: true},
			"blocklist_update":    {Schedule: "0 4 * * *", Enabled: true, RetryOnFail: true, RetryDelay: "1h"},
			"security_cleanup":    {Schedule: "30 3 * * *", Enabled: true},
			"keyserver_retry":     {Schedule: "@every 15m", Enabled: true},
			"cve_update":          {Schedule: "0 5 * * *", Enabled: true, RetryOnFail: true, RetryDelay: "5m"},
			"update_check":        {Schedule: "0 6 * * *", Enabled: true},
			"token_cleanup":       {Schedule: "@every 15m", Enabled: true},
			"ip_block_cleanup":    {Schedule: "@every 1m", Enabled: true},
			"log_rotation":        {Schedule: "0 0 * * *", Enabled: true},
			"backup_daily":        {Schedule: "0 2 * * *", Enabled: true},
			"backup_hourly":       {Schedule: "@hourly", Enabled: false},
			"disk_check":          {Schedule: "@every 5m", Enabled: true},
			"database_check":      {Schedule: "@every 1m", Enabled: true},
			"healthcheck_self":    {Schedule: "@every 5m", Enabled: true},
			"tor_health":          {Schedule: "@every 10m", Enabled: true},
			"i2p_health":          {Schedule: "@every 10m", Enabled: true},
		},
	}
}

// migrateYamlToYml migrates old .yaml files to .yml extension
func migrateYamlToYml(path string) {
	// Only proceed if path ends with .yml
	if !strings.HasSuffix(path, ".yml") {
		return
	}

	// Check for old .yaml version
	oldPath := strings.TrimSuffix(path, ".yml") + ".yaml"

	// Check if old file exists and new file doesn't
	if _, err := os.Stat(oldPath); err == nil {
		if _, err := os.Stat(path); os.IsNotExist(err) {
			// Rename old file to new name
			if err := os.Rename(oldPath, path); err == nil {
				fmt.Printf("Migrated configuration: %s -> %s\n", oldPath, path)
			}
		}
	}
}

// Load loads configuration from a YAML file
func Load(path string) (*Config, error) {
	mu.Lock()
	defer mu.Unlock()
	previousPath, previousConfig := configPath, current

	// Migrate old .yaml to .yml if needed
	migrateYamlToYml(path)

	configPath = path

	configInfo, statErr := os.Lstat(path)
	if os.IsNotExist(statErr) {
		cfg := DefaultConfig()
		if err := saveConfig(cfg, path); err != nil {
			return nil, fmt.Errorf("failed to create default config: %w", err)
		}
		if err := migrateAreaConfig(path); err != nil {
			log.Printf("WARN configuration directory migration skipped: %v", err)
		}
		loadDropIns(cfg, effectiveDropInDirectory(path))
		dnsCredentialInput := cloneDNSCredentials(cfg.Server.SSL.LetsEncrypt.DNSCredentials)
		if len(dnsCredentialInput) > 0 {
			cfg.Server.SSL.LetsEncrypt.DNSCredentials = dnsCredentialInput
		}
		if err := loadSecretsWithFallback(cfg, filepath.Join(filepath.Dir(path), "secrets.yml"), func() *Config {
			if previousPath == path {
				return previousConfig
			}
			return nil
		}()); err != nil {
			return nil, err
		}
		validateBaseURL(cfg)
		if err := validateRateLimitConfig(cfg.Server.RateLimit); err != nil {
			return nil, err
		}
		if err := validateSchedulerTaskTimeouts(cfg); err != nil {
			return nil, err
		}
		if err := validateMaintenanceConfig(cfg); err != nil {
			return nil, err
		}
		validateServerSecurityConfig(cfg)
		validateBackupConfig(cfg)
		cfg.Server.Backup.Encryption.Enabled = cfg.Server.Backup.EncryptionPassword != ""
		validateTrackingConfig(cfg)
		validateI18NConfig(cfg)
		current = cfg
		return cfg, nil
	}
	if statErr != nil {
		return nil, fmt.Errorf("inspect config file: %w", statErr)
	}
	if configInfo.Mode()&os.ModeSymlink != 0 {
		log.Printf("WARN configuration file %s is a symlink; its target permissions were not changed", path)
	} else if !configInfo.Mode().IsRegular() {
		return nil, fmt.Errorf("configuration path is not a regular file")
	} else if configInfo.Mode().Perm() != 0600 {
		if err := os.Chmod(path, 0600); err != nil {
			return nil, fmt.Errorf("secure configuration file: %w", err)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	cfg := DefaultConfig()
	if err := decodeConfigYAML(path, data, cfg); err != nil {
		log.Printf("WARN invalid configuration file %s ignored: %v", path, err)
		if previousPath == path && previousConfig != nil {
			lastGood := *previousConfig
			cfg = &lastGood
		} else {
			cfg = DefaultConfig()
		}
	}
	if err := migrateAreaConfig(path); err != nil {
		log.Printf("WARN configuration directory migration skipped: %v", err)
	}
	loadDropIns(cfg, effectiveDropInDirectory(path))
	dnsCredentialInput := cloneDNSCredentials(cfg.Server.SSL.LetsEncrypt.DNSCredentials)
	if len(dnsCredentialInput) > 0 {
		cfg.Server.SSL.LetsEncrypt.DNSCredentials = dnsCredentialInput
	}
	if err := loadSecretsWithFallback(cfg, filepath.Join(filepath.Dir(path), "secrets.yml"), func() *Config {
		if previousPath == path {
			return previousConfig
		}
		return nil
	}()); err != nil {
		return nil, err
	}
	validateBaseURL(cfg)
	if err := validateRateLimitConfig(cfg.Server.RateLimit); err != nil {
		return nil, err
	}
	if err := validateSchedulerTaskTimeouts(cfg); err != nil {
		return nil, err
	}
	if err := validateMaintenanceConfig(cfg); err != nil {
		return nil, err
	}
	validateServerSecurityConfig(cfg)
	validateBackupConfig(cfg)
	cfg.Server.Backup.Encryption.Enabled = cfg.Server.Backup.EncryptionPassword != ""
	validateTrackingConfig(cfg)
	validateI18NConfig(cfg)

	current = cfg
	return cfg, nil
}

func validateBaseURL(cfg *Config) {
	value := strings.TrimSpace(cfg.Server.BaseURL)
	if value == "" || value == "/" {
		cfg.Server.BaseURL = "/"
		return
	}
	safe, err := paths.SafePath(value)
	if err != nil || safe == "" {
		log.Printf("WARN invalid server.baseurl; using /")
		cfg.Server.BaseURL = "/"
		return
	}
	cfg.Server.BaseURL = "/" + safe
}

func validateRateLimitConfig(limits RateLimitConfig) error {
	for _, item := range []struct {
		name   string
		window int
	}{
		{name: "read", window: limits.Read.Window},
		{name: "write", window: limits.Write.Window},
		{name: "health", window: limits.Health.Window},
		{name: "strict", window: limits.Strict.Window},
		{name: "auth_failures", window: limits.AuthFailures.Window},
	} {
		if item.window < 1 || item.window > 86400 {
			return fmt.Errorf("server.rate_limit.%s.window must be an integer from 1 through 86400 seconds", item.name)
		}
	}
	return nil
}

func validateSchedulerTaskTimeouts(cfg *Config) error {
	for name, task := range cfg.Server.Scheduler.Tasks {
		value := strings.TrimSpace(task.Timeout)
		if value == "" {
			value = "1h"
		}
		timeout, err := time.ParseDuration(value)
		if err != nil || timeout <= 0 {
			return fmt.Errorf("server.scheduler.%s.timeout must be a positive duration", name)
		}
		task.Timeout = value
		cfg.Server.Scheduler.Tasks[name] = task
	}
	return nil
}

func validateMaintenanceConfig(cfg *Config) error {
	if cfg.Server.Notifications.DiskLow.ThresholdPercent < 1 || cfg.Server.Notifications.DiskLow.ThresholdPercent > 100 {
		log.Printf("WARN invalid server.notifications.disk_low.threshold_percent; using 85")
		cfg.Server.Notifications.DiskLow.ThresholdPercent = 85
	}
	cleanup := &cfg.Server.Maintenance.Cleanup
	if cleanup.DiskThreshold < 1 || cleanup.DiskThreshold > 100 {
		log.Printf("WARN invalid server.maintenance.cleanup.disk_threshold; using 90")
		cleanup.DiskThreshold = 90
	}
	if cleanup.LogRetentionDays < 1 {
		log.Printf("WARN invalid server.maintenance.cleanup.log_retention_days; using 7")
		cleanup.LogRetentionDays = 7
	}
	settings := &cfg.Server.Maintenance.SelfHealing
	if strings.TrimSpace(settings.RetryInterval) == "" {
		settings.RetryInterval = "30s"
	}
	interval, err := time.ParseDuration(settings.RetryInterval)
	if err != nil || interval <= 0 {
		log.Printf("WARN invalid server.maintenance.self_healing.retry_interval; using 30s")
		settings.RetryInterval = "30s"
	}
	if settings.MaxAttempts < 0 {
		log.Printf("WARN invalid server.maintenance.self_healing.max_attempts; using 0")
		settings.MaxAttempts = 0
	}
	return nil
}

func validateServerSecurityConfig(cfg *Config) {
	settings := &cfg.Server.Security
	if settings.Blocklists.Action != "reject" && settings.Blocklists.Action != "drop" {
		log.Printf("WARN invalid server.security.blocklists.action; using reject")
		settings.Blocklists.Action = "reject"
	}
	if settings.Blocklists.ExtraSources == nil {
		settings.Blocklists.ExtraSources = []BlocklistSourceConfig{}
	}
	validSources := settings.Blocklists.ExtraSources[:0]
	seenSourceIDs := map[string]bool{"firehol_level1": true}
	for index, source := range settings.Blocklists.ExtraSources {
		id := strings.TrimSpace(source.ID)
		validID := id != "" && !seenSourceIDs[id]
		for _, char := range id {
			validID = validID && ((char >= 'a' && char <= 'z') || (char >= '0' && char <= '9') || char == '_')
		}
		parsedURL, urlErr := url.Parse(strings.TrimSpace(source.URL))
		validType := source.Type == "ip" || source.Type == "domain"
		if !validID || !validType || urlErr != nil || parsedURL.Scheme != "https" || parsedURL.Host == "" {
			log.Printf("WARN invalid server.security.blocklists.extra_sources[%d]; skipping invalid id, type or HTTPS URL", index)
			continue
		}
		source.ID = id
		seenSourceIDs[id] = true
		validSources = append(validSources, source)
	}
	settings.Blocklists.ExtraSources = validSources
	settings.BlockedIPs = validateIPNetworkList("server.security.blocked_ips", settings.BlockedIPs)
	settings.Allowlist = validateIPNetworkList("security.allowlist", settings.Allowlist)
	if settings.Reports.RetentionDays < 1 {
		log.Printf("WARN invalid server.security.reports.retention_days; using 365")
		settings.Reports.RetentionDays = 365
	}
	flood := &settings.AbuseDetection.RequestFlood
	if flood.Multiplier < 1 || flood.Multiplier > 1000 {
		log.Printf("WARN invalid server.security.abuse_detection.request_flood.multiplier; using 10")
		flood.Multiplier = 10
	}
	if duration, err := time.ParseDuration(flood.Window); err != nil || duration <= 0 {
		log.Printf("WARN invalid server.security.abuse_detection.request_flood.window; using 60s")
		flood.Window = "60s"
	}
	if duration, err := time.ParseDuration(flood.BlockDuration); err != nil || duration <= 0 {
		log.Printf("WARN invalid server.security.abuse_detection.request_flood.block_duration; using 1h")
		flood.BlockDuration = "1h"
	}
	webSecurity := &cfg.Web.Security
	validKeyservers := webSecurity.Keyservers[:0]
	for index, host := range webSecurity.Keyservers {
		host = strings.TrimSpace(strings.ToLower(host))
		if host == "" || strings.ContainsAny(host, ":/?#@ \\[]") {
			log.Printf("WARN invalid web.security.keyservers[%d]; skipping invalid host", index)
			continue
		}
		webSecurity.Keyservers = append(validKeyservers, host)
		validKeyservers = webSecurity.Keyservers
	}
	webSecurity.Keyservers = validKeyservers
}

func validateIPNetworkList(name string, entries []IPNetworkConfig) []IPNetworkConfig {
	valid := entries[:0]
	for index, entry := range entries {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(entry.CIDR))
		if err != nil {
			if address, addressErr := netip.ParseAddr(strings.TrimSpace(entry.CIDR)); addressErr == nil {
				prefix = netip.PrefixFrom(address, address.BitLen())
			} else {
				log.Printf("WARN invalid %s[%d].cidr; skipping entry", name, index)
				continue
			}
		}
		entry.CIDR = prefix.Masked().String()
		valid = append(valid, entry)
	}
	return valid
}

func validateBackupConfig(cfg *Config) {
	retention := &cfg.Server.Backup.Retention
	if retention.MaxBackups < 1 {
		log.Printf("WARN invalid server.backup.retention.max_backups; using default 1")
		retention.MaxBackups = 1
	} else if retention.MaxBackups > 7 {
		log.Printf("WARN server.backup.retention.max_backups exceeds recommended 7")
	}
	for _, item := range []struct {
		name        string
		value       *int
		maximum     int
		recommended int
	}{
		{name: "keep_weekly", value: &retention.KeepWeekly, maximum: 52, recommended: 8},
		{name: "keep_monthly", value: &retention.KeepMonthly, maximum: 12, recommended: 12},
		{name: "keep_yearly", value: &retention.KeepYearly, maximum: 10, recommended: 2},
	} {
		if *item.value < 0 || *item.value > item.maximum {
			log.Printf("WARN invalid server.backup.retention.%s; using default 0", item.name)
			*item.value = 0
		} else if *item.value > item.recommended {
			log.Printf("WARN server.backup.retention.%s exceeds recommended %d", item.name, item.recommended)
		}
	}
	if !validBackupRetentionSize(retention.MaxTotalSize) {
		log.Printf("WARN invalid server.backup.retention.max_total_size; using default 10%%")
		retention.MaxTotalSize = "10%"
	}
	if strings.TrimSpace(retention.MaxTotalSize) == "" {
		retention.MaxTotalSize = "10%"
	}
}

func validBackupRetentionSize(value string) bool {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", "0", "false", "no", "none", "disable", "disabled", "off":
		return true
	}
	if strings.HasSuffix(value, "%") {
		percentage, err := strconv.Atoi(strings.TrimSuffix(value, "%"))
		return err == nil && percentage >= 1 && percentage <= 100
	}
	for _, suffix := range []string{"kib", "mib", "gib", "tib", "kb", "mb", "gb", "tb", "b", "k", "m", "g", "t"} {
		if strings.HasSuffix(value, suffix) {
			value = strings.TrimSpace(strings.TrimSuffix(value, suffix))
			break
		}
	}
	amount, err := strconv.ParseFloat(value, 64)
	return err == nil && amount >= 0 && amount <= float64(^uint64(0)>>1)
}

func effectiveDropInDirectory(configPath string) string {
	newDirectory := filepath.Join(filepath.Dir(configPath), "server.d")
	if _, err := os.Lstat(newDirectory); err == nil {
		return newDirectory
	}
	return filepath.Join(filepath.Dir(configPath), "yaml.d")
}

func loadDropIns(cfg *Config, directory string) {
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return
	}
	if err != nil || (!info.IsDir() && info.Mode()&os.ModeSymlink == 0) {
		log.Printf("WARN configuration drop-in directory is unavailable: %s", directory)
		return
	}
	if info.Mode()&os.ModeSymlink == 0 {
		if err := os.Chmod(directory, 0700); err != nil {
			log.Printf("WARN cannot secure configuration drop-in directory %s: %v", directory, err)
			return
		}
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		log.Printf("WARN cannot read configuration drop-in directory %s: %v", directory, err)
		return
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := entry.Name()
		extension := filepath.Ext(name)
		if strings.HasPrefix(name, ".") || (extension != ".yml" && extension != ".yaml") {
			continue
		}
		path := filepath.Join(directory, name)
		linkInfo, linkErr := os.Lstat(path)
		if linkErr != nil {
			continue
		}
		resolved, resolveErr := filepath.EvalSymlinks(path)
		if resolveErr != nil {
			log.Printf("WARN cannot resolve configuration drop-in %s: %v", name, resolveErr)
			continue
		}
		fileInfo, statErr := os.Stat(resolved)
		if statErr != nil || !fileInfo.Mode().IsRegular() {
			continue
		}
		if linkInfo.Mode()&os.ModeSymlink == 0 {
			if err := os.Chmod(resolved, 0600); err != nil {
				log.Printf("WARN cannot secure configuration drop-in %s: %v", name, err)
				continue
			}
		}
		content, readErr := os.ReadFile(resolved)
		if readErr != nil {
			log.Printf("WARN cannot read configuration drop-in %s: %v", name, readErr)
			continue
		}
		current, marshalErr := yaml.Marshal(cfg)
		if marshalErr != nil {
			log.Printf("WARN cannot snapshot configuration before drop-in %s: %v", name, marshalErr)
			continue
		}
		candidate := DefaultConfig()
		if err := yaml.Unmarshal(current, candidate); err != nil {
			log.Printf("WARN cannot copy configuration before drop-in %s: %v", name, err)
			continue
		}
		candidate.Server.I18N.DefaultLanguageConfigured = cfg.Server.I18N.DefaultLanguageConfigured
		if err := decodeConfigYAML(path, content, candidate); err != nil {
			log.Printf("WARN invalid configuration drop-in %s: %v", name, err)
			continue
		}
		*cfg = *candidate
		log.Printf("loaded configuration drop-in %s", name)
	}
}

type secretsFile struct {
	Server struct {
		Token   string `yaml:"token"`
		Metrics struct {
			Auth struct {
				Tokens map[string]string `yaml:"tokens"`
			} `yaml:"auth"`
		} `yaml:"metrics"`
		Notifications struct {
			Email struct {
				SMTP struct {
					Password string `yaml:"password"`
				} `yaml:"smtp"`
			} `yaml:"email"`
		} `yaml:"notifications"`
		Backup struct {
			EncryptionPassword string `yaml:"encryption_password"`
		} `yaml:"backup"`
		Database struct {
			Token    string `yaml:"token"`
			Password string `yaml:"password"`
			URL      string `yaml:"url"`
		} `yaml:"database"`
		Cache struct {
			Password string `yaml:"password"`
			URL      string `yaml:"url"`
		} `yaml:"cache"`
		Security struct {
			EncryptionKey                 string `yaml:"encryption_key"`
			EncryptionKeyVersion          int    `yaml:"encryption_key_version"`
			InstallationSecret            string `yaml:"installation_secret"`
			InstallationSecretPrevious    string `yaml:"installation_secret_previous"`
			InstallationSecretPreviousExp string `yaml:"installation_secret_previous_expires"`
			EncryptionKeyPrevious         string `yaml:"encryption_key_previous"`
			EncryptionKeyPreviousExp      string `yaml:"encryption_key_previous_expires"`
		} `yaml:"security"`
		Pages struct {
			Contact struct {
				CaptchaSecretKey string `yaml:"captcha_secret_key"`
			} `yaml:"contact"`
		} `yaml:"pages"`
		SSL struct {
			LetsEncrypt struct {
				DNSCredentials map[string]string `yaml:"dns_credentials"`
			} `yaml:"letsencrypt"`
		} `yaml:"ssl"`
		Contact map[string]struct {
			Webhooks map[string]string `yaml:"webhooks"`
		} `yaml:"contact"`
	} `yaml:"server"`
	Data struct {
		CVE struct {
			APIKey string `yaml:"api_key"`
		} `yaml:"cve"`
	} `yaml:"data"`
}

// LegacyDatabaseSecrets returns legacy rotation values that must be imported
// into app_secrets before the migration removes them from secrets.yml.
func LegacyDatabaseSecrets(path string) (map[string]string, error) {
	document, err := readYAMLMapIfExists(path)
	if err != nil {
		return nil, err
	}
	paths := map[string][]string{
		"installation_secret":                {"server", "security", "installation_secret"},
		"installation_secret_previous":       {"server", "security", "installation_secret_previous"},
		"installation_secret_previous_until": {"server", "security", "installation_secret_previous_expires"},
		"encryption_key_previous":            {"server", "security", "encryption_key_previous"},
		"encryption_key_previous_until":      {"server", "security", "encryption_key_previous_expires"},
	}
	values := make(map[string]string)
	for name, keyPath := range paths {
		value, exists := getYAMLPath(document, keyPath)
		if !exists || value == nil {
			continue
		}
		text := strings.TrimSpace(fmt.Sprint(value))
		if text != "" && text != "<nil>" {
			values[name] = text
		}
	}
	return values, nil
}

// RemoveLegacyDatabaseSecrets removes only the legacy values after a
// successful database import.
func RemoveLegacyDatabaseSecrets(path string) error {
	document, err := readYAMLMapIfExists(path)
	if err != nil {
		return err
	}
	paths := [][]string{
		{"server", "security", "installation_secret"},
		{"server", "security", "installation_secret_previous"},
		{"server", "security", "installation_secret_previous_expires"},
		{"server", "security", "encryption_key_previous"},
		{"server", "security", "encryption_key_previous_expires"},
	}
	changed := false
	for _, keyPath := range paths {
		if _, exists := removeYAMLPath(document, keyPath); exists {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return writeMergedSecrets(path, document)
}

func loadSecrets(cfg *Config, path string) error {
	return loadSecretsWithFallback(cfg, path, nil)
}

func loadSecretsWithFallback(cfg *Config, path string, lastGood *Config) error {
	generatedSecretsMu.Lock()
	generatedSecretNames = nil
	generatedTokenValue = ""
	generatedSecretsMu.Unlock()
	generated := make([]string, 0, 4)
	document := make(map[string]interface{})
	content, readErr := os.ReadFile(path)
	malformed := false
	if readErr == nil {
		if err := yaml.Unmarshal(content, &document); err != nil {
			log.Printf("WARN invalid secrets file %s ignored; retaining last good secret values", path)
			document = make(map[string]interface{})
			malformed = true
		}
	} else if !os.IsNotExist(readErr) {
		return fmt.Errorf("read secrets file: %w", readErr)
	}
	normalizeSecretsDocument(document)
	if info, err := os.Lstat(path); err == nil {
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("secrets file is not a regular file")
		}
		if info.Mode().Perm() != 0600 {
			if err := os.Chmod(path, 0600); err != nil {
				return fmt.Errorf("secure secrets file: %w", err)
			}
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect secrets file: %w", err)
	}
	if malformed && lastGood != nil {
		seedSecretsFromConfig(document, lastGood)
	}
	sourceSecretsSeeded := seedSecretsFromConfig(document, cfg)
	configSecretsSeeded, err := seedSecretsFromConfigFiles(document, configPath)
	if err != nil {
		return fmt.Errorf("read secrets from configuration sources: %w", err)
	}
	generatedToken := false
	changed := sourceSecretsSeeded || configSecretsSeeded
	if len(cfg.Server.SSL.LetsEncrypt.DNSCredentials) > 0 {
		setYAMLPathOverride(document, []string{"server", "ssl", "letsencrypt", "dns_credentials"}, cfg.Server.SSL.LetsEncrypt.DNSCredentials)
		changed = true
	}
	token := strings.TrimSpace(fmt.Sprint(getYAMLPathValue(document, []string{"server", "token"})))
	if token == "" || token == "<nil>" {
		token, err = randomOperatorToken()
		if err != nil {
			return fmt.Errorf("generate operator token: %w", err)
		}
		setYAMLPathOverride(document, []string{"server", "token"}, token)
		generatedToken = true
		changed = true
		generated = append(generated, "server.token")
	}
	keyText := strings.TrimSpace(fmt.Sprint(getYAMLPathValue(document, []string{"server", "security", "encryption_key"})))
	if keyText == "" || keyText == "<nil>" {
		keyBytes := make([]byte, 32)
		if _, err := rand.Read(keyBytes); err != nil {
			return fmt.Errorf("generate encryption key: %w", err)
		}
		keyText = base64.StdEncoding.EncodeToString(keyBytes)
		setYAMLPathOverride(document, []string{"server", "security", "encryption_key"}, keyText)
		setYAMLPathOverride(document, []string{"server", "security", "encryption_key_version"}, 1)
		changed = true
		generated = append(generated, "server.security.encryption_key")
	} else if version, exists := getYAMLPath(document, []string{"server", "security", "encryption_key_version"}); !exists || fmt.Sprint(version) == "0" {
		setYAMLPathOverride(document, []string{"server", "security", "encryption_key_version"}, 1)
		changed = true
	}
	webhooksBefore := generatedWebhookSecretNames(document)
	webhookSecretsChanged, err := ensureWebhookSecrets(document)
	if err != nil {
		return err
	}
	changed = changed || webhookSecretsChanged
	if webhookSecretsChanged {
		generated = append(generated, differenceStrings(generatedWebhookSecretNames(document), webhooksBefore)...)
	}
	secrets := secretsFile{}
	fallback := make(map[string]interface{})
	if lastGood != nil {
		seedSecretsFromConfig(fallback, lastGood)
	}
	seedSecretsFromConfig(fallback, cfg)
	fallbackBytes, marshalErr := yaml.Marshal(fallback)
	if marshalErr != nil {
		return fmt.Errorf("encode default secrets: %w", marshalErr)
	}
	if err := yaml.Unmarshal(fallbackBytes, &secrets); err != nil {
		return fmt.Errorf("decode default secrets: %w", err)
	}
	if !malformed {
		encoded, marshalErr := yaml.Marshal(document)
		if marshalErr != nil {
			return fmt.Errorf("encode merged secrets: %w", marshalErr)
		}
		if err := decodeConfigYAML(path, encoded, &secrets); err != nil {
			log.Printf("WARN invalid secrets file %s ignored; retaining last good secret values", path)
			malformed = true
		}
	}
	if secrets.Server.Token == "" && generatedToken {
		secrets.Server.Token = token
	}
	if secrets.Server.Security.EncryptionKey == "" {
		secrets.Server.Security.EncryptionKey = keyText
	}
	key, err := base64.StdEncoding.DecodeString(secrets.Server.Security.EncryptionKey)
	if err != nil || len(key) != 32 {
		log.Printf("WARN invalid secrets value %s: server.security.encryption_key; using a generated key", path)
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return fmt.Errorf("generate encryption key: %w", err)
		}
		secrets.Server.Security.EncryptionKey = base64.StdEncoding.EncodeToString(key)
		secrets.Server.Security.EncryptionKeyVersion = 1
		changed = true
		generated = append(generated, "server.security.encryption_key")
	}
	if secrets.Server.Token == "" {
		log.Printf("WARN invalid secrets value %s: server.token; generating a replacement", path)
		secrets.Server.Token, err = randomOperatorToken()
		if err != nil {
			return fmt.Errorf("generate operator token: %w", err)
		}
		setYAMLPathOverride(document, []string{"server", "token"}, secrets.Server.Token)
		generatedToken = true
		changed = true
		generated = append(generated, "server.token")
	}
	if err != nil || len(key) != 32 {
		setYAMLPathOverride(document, []string{"server", "security", "encryption_key"}, secrets.Server.Security.EncryptionKey)
		setYAMLPathOverride(document, []string{"server", "security", "encryption_key_version"}, 1)
	}
	credentials, err := encryptDNSCredentials(secrets.Server.SSL.LetsEncrypt.DNSCredentials, key)
	if err != nil {
		return fmt.Errorf("encrypt Let's Encrypt DNS credentials: %w", err)
	}
	if !equalStringMap(credentials, secrets.Server.SSL.LetsEncrypt.DNSCredentials) {
		changed = true
	}
	if len(credentials) > 0 {
		setYAMLPathOverride(document, []string{"server", "ssl", "letsencrypt", "dns_credentials"}, credentials)
	} else {
		removeYAMLPath(document, []string{"server", "ssl", "letsencrypt", "dns_credentials"})
	}
	decryptedCredentials, err := decryptDNSCredentials(credentials, key)
	if err != nil {
		return fmt.Errorf("decrypt Let's Encrypt DNS credentials: %w", err)
	}
	backupPassword := ""
	if strings.TrimSpace(secrets.Server.Backup.EncryptionPassword) != "" {
		backupPassword, err = EncryptSecretValue(secrets.Server.Backup.EncryptionPassword, key)
		if err != nil {
			return fmt.Errorf("encrypt backup encryption password: %w", err)
		}
		if backupPassword != secrets.Server.Backup.EncryptionPassword {
			changed = true
		}
		setYAMLPathOverride(document, []string{"server", "backup", "encryption_password"}, backupPassword)
		backupPassword, err = DecryptSecretValue(backupPassword, key)
		if err != nil {
			return fmt.Errorf("decrypt backup encryption password: %w", err)
		}
	} else {
		removeYAMLPath(document, []string{"server", "backup", "encryption_password"})
	}
	secretsWritten := false
	if changed && !malformed {
		if err := writeMergedSecrets(path, document); err != nil {
			return fmt.Errorf("write normalized secrets: %w", err)
		}
		secretsWritten = true
	}
	if !malformed && configPath != "" {
		if err := removeConfigSecretInputs(configPath); err != nil {
			log.Printf("WARN could not remove migrated secrets from configuration: %v", err)
		}
	}
	if (len(credentials) > 0 || backupPassword != "") && !malformed && (secretsWritten || !changed) {
		if err := removeDNSCredentialInputs(path); err != nil {
			return fmt.Errorf("remove plaintext DNS credentials from configuration: %w", err)
		}
	}
	generatedSecretsMu.Lock()
	generatedSecretNames = uniqueStrings(generated)
	if generatedToken {
		generatedTokenValue = secrets.Server.Token
	}
	generatedSecretsMu.Unlock()
	{
		cfg.Server.Token = secrets.Server.Token
		cfg.Server.EncryptionKey = key
		cfg.Server.Security.EncryptionKey = secrets.Server.Security.EncryptionKey
		cfg.Server.Security.EncryptionKeyVersion = secrets.Server.Security.EncryptionKeyVersion
		if cfg.Server.Security.EncryptionKeyVersion == 0 {
			cfg.Server.Security.EncryptionKeyVersion = 1
		}
		cfg.Server.Pages.Contact.CaptchaSecretKey = secrets.Server.Pages.Contact.CaptchaSecretKey
		cfg.Server.SSL.LetsEncrypt.DNSCredentials = decryptedCredentials
		cfg.Server.Backup.EncryptionPassword = backupPassword
		cfg.Data.CVE.APIKey = secrets.Data.CVE.APIKey
		for role, values := range secrets.Server.Contact {
			if recipient, ok := contactRecipient(&cfg.Server.Contact, role); ok {
				recipient.Webhooks = values.Webhooks
			}
		}
		cfg.Server.Metrics.Auth.Tokens = secrets.Server.Metrics.Auth.Tokens
		cfg.Server.Notifications.Email.SMTP.Password = secrets.Server.Notifications.Email.SMTP.Password
		cfg.Server.Database.Token = secrets.Server.Database.Token
		cfg.Server.Database.Password = secrets.Server.Database.Password
		cfg.Server.Cache.Password = secrets.Server.Cache.Password
		if secrets.Server.Database.URL != "" {
			cfg.Server.Database.URL = secrets.Server.Database.URL
		}
		if secrets.Server.Cache.URL != "" {
			cfg.Server.Cache.URL = secrets.Server.Cache.URL
		}
		if secrets.Server.Backup.EncryptionPassword != "" {
			cfg.Server.Backup.EncryptionPassword = secrets.Server.Backup.EncryptionPassword
		}
		return nil
	}
}

// EncryptSecretValue stores one configuration secret as enc:v1: plus the
// base64 encoding of its AES-256-GCM nonce and ciphertext.
func EncryptSecretValue(value string, key []byte) (string, error) {
	if strings.HasPrefix(value, "enc:v1:") {
		if _, err := DecryptSecretValue(value, key); err != nil {
			return "", err
		}
		return value, nil
	}
	if value == "" {
		return "", nil
	}
	if len(key) != 32 {
		return "", errors.New("configuration encryption key must contain 32 bytes")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("initialize configuration secret encryption: %w", err)
	}
	sealed, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("initialize configuration secret encryption: %w", err)
	}
	nonce := make([]byte, sealed.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", fmt.Errorf("generate configuration secret nonce: %w", err)
	}
	ciphertext := sealed.Seal(nonce, nonce, []byte(value), nil)
	return "enc:v1:" + base64.StdEncoding.EncodeToString(ciphertext), nil
}

// DecryptSecretValue returns a secret in memory. Legacy plaintext values are
// accepted for migration and are encrypted when the configuration is saved.
func DecryptSecretValue(value string, key []byte) (string, error) {
	if !strings.HasPrefix(value, "enc:v1:") {
		return value, nil
	}
	if len(key) != 32 {
		return "", errors.New("configuration encryption key must contain 32 bytes")
	}
	encoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(value, "enc:v1:"))
	if err != nil {
		return "", errors.New("configuration secret has invalid encrypted encoding")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", fmt.Errorf("initialize configuration secret decryption: %w", err)
	}
	opened, err := cipher.NewGCM(block)
	if err != nil {
		return "", fmt.Errorf("initialize configuration secret decryption: %w", err)
	}
	if len(encoded) < opened.NonceSize()+opened.Overhead() {
		return "", errors.New("configuration secret is truncated")
	}
	nonce, ciphertext := encoded[:opened.NonceSize()], encoded[opened.NonceSize():]
	plaintext, err := opened.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return "", errors.New("configuration secret authentication failed")
	}
	return string(plaintext), nil
}

func encryptDNSCredentials(credentials map[string]string, key []byte) (map[string]string, error) {
	if len(credentials) == 0 {
		return nil, nil
	}
	result := make(map[string]string, len(credentials))
	for name, value := range credentials {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("DNS credential environment variable name is empty")
		}
		secured, err := EncryptSecretValue(value, key)
		if err != nil {
			return nil, fmt.Errorf("encrypt DNS credential %s: %w", name, err)
		}
		result[name] = secured
	}
	return result, nil
}

func decryptDNSCredentials(credentials map[string]string, key []byte) (map[string]string, error) {
	if len(credentials) == 0 {
		return nil, nil
	}
	result := make(map[string]string, len(credentials))
	for name, value := range credentials {
		if strings.TrimSpace(name) == "" {
			return nil, errors.New("DNS credential environment variable name is empty")
		}
		plaintext, err := DecryptSecretValue(value, key)
		if err != nil {
			return nil, fmt.Errorf("decrypt DNS credential %s: %w", name, err)
		}
		result[name] = plaintext
	}
	return result, nil
}

func equalStringMap(left, right map[string]string) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		if right[key] != value {
			return false
		}
	}
	return true
}

func cloneDNSCredentials(credentials map[string]string) map[string]string {
	if len(credentials) == 0 {
		return nil
	}
	clone := make(map[string]string, len(credentials))
	for name, value := range credentials {
		clone[name] = value
	}
	return clone
}

func removeDNSCredentialInputs(secretsPath string) error {
	directory := filepath.Dir(secretsPath)
	mainConfig := filepath.Join(directory, "server.yml")
	if configPath != "" && filepath.Dir(configPath) == directory {
		mainConfig = configPath
	}
	files := []string{mainConfig, mainConfig + ".bak", filepath.Join(directory, "server.yml.bak")}
	dropins, err := filepath.Glob(filepath.Join(directory, "server.d", "*.yml"))
	if err != nil {
		return err
	}
	files = append(files, dropins...)
	legacyDropins, err := filepath.Glob(filepath.Join(directory, "server.d", "*.yaml"))
	if err != nil {
		return err
	}
	files = append(files, legacyDropins...)
	for _, filename := range files {
		info, err := os.Lstat(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		document, err := readYAMLMapIfExists(filename)
		if err != nil {
			return fmt.Errorf("read %s: %w", filepath.Base(filename), err)
		}
		_, dnsExists := removeYAMLPath(document, []string{"server", "ssl", "letsencrypt", "dns_credentials"})
		_, backupExists := removeYAMLPath(document, []string{"server", "backup", "encryption_password"})
		if !dnsExists && !backupExists {
			continue
		}
		if err := writeMergedSecrets(filename, document); err != nil {
			return fmt.Errorf("rewrite %s without plaintext DNS credentials: %w", filepath.Base(filename), err)
		}
	}
	return nil
}

func ensureWebhookSecrets(document map[string]interface{}) (bool, error) {
	contact, ok := asYAMLMap(getYAMLPathValue(document, []string{"server", "contact"}))
	if !ok {
		return false, nil
	}
	changed := false
	for _, roleValue := range contact {
		role, ok := asYAMLMap(roleValue)
		if !ok {
			continue
		}
		webhooks, ok := asYAMLMap(role["webhooks"])
		if !ok {
			continue
		}
		for transport, value := range webhooks {
			url, ok := value.(string)
			if !ok || strings.TrimSpace(url) == "" || strings.HasSuffix(transport, "_secret") {
				continue
			}
			secretKey := transport + "_secret"
			if secret, exists := webhooks[secretKey]; exists && strings.TrimSpace(fmt.Sprint(secret)) != "" {
				continue
			}
			secret := make([]byte, 32)
			if _, err := rand.Read(secret); err != nil {
				return false, fmt.Errorf("generate webhook secret: %w", err)
			}
			webhooks[secretKey] = base64.RawURLEncoding.EncodeToString(secret)
			changed = true
		}
	}
	return changed, nil
}

func uniqueStrings(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}

func differenceStrings(values, existing []string) []string {
	known := make(map[string]struct{}, len(existing))
	for _, value := range existing {
		known[value] = struct{}{}
	}
	var result []string
	for _, value := range values {
		if _, exists := known[value]; !exists {
			result = append(result, value)
		}
	}
	return result
}

func generatedWebhookSecretNames(document map[string]interface{}) []string {
	contact, ok := asYAMLMap(getYAMLPathValue(document, []string{"server", "contact"}))
	if !ok {
		return nil
	}
	var names []string
	for roleName, roleValue := range contact {
		role, ok := asYAMLMap(roleValue)
		if !ok {
			continue
		}
		webhooks, ok := asYAMLMap(role["webhooks"])
		if !ok {
			continue
		}
		for name, value := range webhooks {
			if strings.HasSuffix(name, "_secret") && strings.TrimSpace(fmt.Sprint(value)) != "" {
				names = append(names, "server.contact."+roleName+".webhooks."+name)
			}
		}
	}
	return uniqueStrings(names)
}

func seedSecretsFromConfigFiles(document map[string]interface{}, serverPath string) (bool, error) {
	if serverPath == "" {
		return false, nil
	}
	type secretPath struct {
		source []string
		target []string
	}
	paths := []secretPath{
		{[]string{"server", "token"}, []string{"server", "token"}},
		{[]string{"security", "encryption_key"}, []string{"server", "security", "encryption_key"}},
		{[]string{"security", "encryption_key_version"}, []string{"server", "security", "encryption_key_version"}},
		{[]string{"notify", "email", "smtp_password"}, []string{"server", "notifications", "email", "smtp", "password"}},
		{[]string{"db", "password"}, []string{"server", "database", "password"}},
		{[]string{"db", "token"}, []string{"server", "database", "token"}},
		{[]string{"db", "url"}, []string{"server", "database", "url"}},
		{[]string{"cache", "password"}, []string{"server", "cache", "password"}},
		{[]string{"cache", "url"}, []string{"server", "cache", "url"}},
		{[]string{"page", "contact", "captcha_secret_key"}, []string{"server", "pages", "contact", "captcha_secret_key"}},
		{[]string{"ssl", "letsencrypt", "dns_credentials"}, []string{"server", "ssl", "letsencrypt", "dns_credentials"}},
		{[]string{"data", "cve", "api_key"}, []string{"data", "cve", "api_key"}},
		{[]string{"backup", "encryption", "password"}, []string{"server", "backup", "encryption_password"}},
		{[]string{"metrics", "prometheus", "token"}, []string{"server", "metrics", "prometheus", "token"}},
		{[]string{"metrics", "grafana", "token"}, []string{"server", "metrics", "grafana", "token"}},
		{[]string{"metrics", "loki", "token", "pull"}, []string{"server", "metrics", "loki", "token", "pull"}},
		{[]string{"metrics", "loki", "token", "push"}, []string{"server", "metrics", "loki", "token", "push"}},
		{[]string{"metrics", "loki", "username"}, []string{"server", "metrics", "loki", "username"}},
		{[]string{"metrics", "loki", "password"}, []string{"server", "metrics", "loki", "password"}},
		{[]string{"server", "notifications", "email", "smtp", "password"}, []string{"server", "notifications", "email", "smtp", "password"}},
		{[]string{"server", "database", "password"}, []string{"server", "database", "password"}},
		{[]string{"server", "database", "token"}, []string{"server", "database", "token"}},
		{[]string{"server", "database", "url"}, []string{"server", "database", "url"}},
		{[]string{"server", "cache", "password"}, []string{"server", "cache", "password"}},
		{[]string{"server", "cache", "url"}, []string{"server", "cache", "url"}},
		{[]string{"server", "pages", "contact", "captcha_secret_key"}, []string{"server", "pages", "contact", "captcha_secret_key"}},
		{[]string{"server", "ssl", "letsencrypt", "dns_credentials"}, []string{"server", "ssl", "letsencrypt", "dns_credentials"}},
		{[]string{"server", "backup", "encryption_password"}, []string{"server", "backup", "encryption_password"}},
	}
	files := []string{serverPath}
	dropInDirectory := filepath.Join(filepath.Dir(serverPath), "server.d")
	entries, err := os.ReadDir(dropInDirectory)
	if err != nil && !os.IsNotExist(err) {
		return false, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml") {
			continue
		}
		files = append(files, filepath.Join(dropInDirectory, entry.Name()))
	}
	initial := cloneSecretMap(document)
	changed := false
	for _, filename := range files {
		source, err := readYAMLMapIfExists(filename)
		if err != nil {
			continue
		}
		for _, path := range paths {
			value, exists := getYAMLPath(source, path.source)
			if !exists || value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" || fmt.Sprint(value) == "<nil>" {
				continue
			}
			if isConnectionURLPath(path.source) && !isCredentialURL(fmt.Sprint(value)) {
				continue
			}
			if existing, exists := getYAMLPath(initial, path.target); exists && existing != nil && strings.TrimSpace(fmt.Sprint(existing)) != "" && fmt.Sprint(existing) != "<nil>" {
				continue
			}
			setYAMLPathOverride(document, path.target, value)
			changed = true
		}
		contact, ok := asYAMLMap(source["contact"])
		if ok {
			for roleName, value := range contact {
				role, ok := asYAMLMap(value)
				if !ok {
					continue
				}
				for name, value := range role {
					if !strings.HasPrefix(name, "webhooks_") || value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" {
						continue
					}
					setYAMLPathOverride(document, []string{"server", "contact", roleName, "webhooks", strings.TrimPrefix(name, "webhooks_")}, value)
					changed = true
				}
			}
		}
	}
	return changed, nil
}

func isConnectionURLPath(path []string) bool {
	return (len(path) == 2 && (path[0] == "db" || path[0] == "cache") && path[1] == "url") ||
		(len(path) == 3 && path[0] == "server" && (path[1] == "database" || path[1] == "cache") && path[2] == "url")
}

func seedSecretsFromConfig(document map[string]interface{}, cfg *Config) bool {
	changed := false
	for _, item := range []struct {
		path  []string
		value interface{}
	}{
		{[]string{"server", "token"}, cfg.Server.Token},
		{[]string{"server", "security", "encryption_key"}, cfg.Server.Security.EncryptionKey},
		{[]string{"server", "security", "encryption_key_version"}, cfg.Server.Security.EncryptionKeyVersion},
		{[]string{"server", "notifications", "email", "smtp", "password"}, cfg.Server.Notifications.Email.SMTP.Password},
		{[]string{"server", "database", "token"}, cfg.Server.Database.Token},
		{[]string{"server", "database", "password"}, cfg.Server.Database.Password},
		{[]string{"server", "cache", "password"}, cfg.Server.Cache.Password},
		{[]string{"server", "pages", "contact", "captcha_secret_key"}, cfg.Server.Pages.Contact.CaptchaSecretKey},
		{[]string{"server", "ssl", "letsencrypt", "dns_credentials"}, cfg.Server.SSL.LetsEncrypt.DNSCredentials},
		{[]string{"data", "cve", "api_key"}, cfg.Data.CVE.APIKey},
		{[]string{"server", "backup", "encryption_password"}, cfg.Server.Backup.EncryptionPassword},
	} {
		changed = setYAMLPathIfMissing(document, item.path, item.value) || changed
	}
	if isCredentialURL(cfg.Server.Database.URL) {
		changed = setYAMLPathIfMissing(document, []string{"server", "database", "url"}, cfg.Server.Database.URL) || changed
	}
	if isCredentialURL(cfg.Server.Cache.URL) {
		changed = setYAMLPathIfMissing(document, []string{"server", "cache", "url"}, cfg.Server.Cache.URL) || changed
	}
	for name, token := range cfg.Server.Metrics.Auth.Tokens {
		changed = setYAMLPathIfMissing(document, []string{"server", "metrics", "auth", "tokens", name}, token) || changed
	}
	for _, role := range []struct {
		name      string
		recipient *ContactRecipientConfig
	}{
		{"admin", &cfg.Server.Contact.Admin}, {"security", &cfg.Server.Contact.Security},
		{"abuse", &cfg.Server.Contact.Abuse}, {"general", &cfg.Server.Contact.General},
		{"dpo", &cfg.Server.Contact.DPO},
	} {
		for transport, value := range role.recipient.Webhooks {
			changed = setYAMLPathIfMissing(document, []string{"server", "contact", role.name, "webhooks", transport}, value) || changed
		}
	}
	return changed
}

func setYAMLPathIfMissing(document map[string]interface{}, path []string, value interface{}) bool {
	if value == nil || strings.TrimSpace(fmt.Sprint(value)) == "" || fmt.Sprint(value) == "<nil>" {
		return false
	}
	if existing, exists := getYAMLPath(document, path); exists && strings.TrimSpace(fmt.Sprint(existing)) != "" && fmt.Sprint(existing) != "<nil>" {
		return false
	}
	setYAMLPathOverride(document, path, value)
	return true
}

func contactRecipient(contact *ContactConfig, role string) (*ContactRecipientConfig, bool) {
	switch role {
	case "admin":
		return &contact.Admin, true
	case "security":
		return &contact.Security, true
	case "abuse":
		return &contact.Abuse, true
	case "general":
		return &contact.General, true
	case "dpo":
		return &contact.DPO, true
	default:
		return nil, false
	}
}

// SaveMetricsTokens persists metrics service credentials in the private secrets file.
func SaveMetricsTokens(path string, tokens map[string]string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read secrets file: %w", err)
	}
	var document map[string]interface{}
	if err := yaml.Unmarshal(data, &document); err != nil {
		return fmt.Errorf("parse secrets file: %w", err)
	}
	server, _ := document["server"].(map[string]interface{})
	if server == nil {
		server = map[string]interface{}{}
		document["server"] = server
	}
	metrics, _ := server["metrics"].(map[string]interface{})
	if metrics == nil {
		metrics = map[string]interface{}{}
		server["metrics"] = metrics
	}
	auth, _ := metrics["auth"].(map[string]interface{})
	if auth == nil {
		auth = map[string]interface{}{}
		metrics["auth"] = auth
	}
	auth["tokens"] = tokens
	encoded, err := yaml.Marshal(document)
	if err != nil {
		return fmt.Errorf("encode secrets file: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".secrets-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary secrets file: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

func randomOperatorToken() (string, error) {
	const alphabet = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	result := make([]byte, 32)
	buffer := make([]byte, 64)
	for offset := 0; offset < len(result); {
		if _, err := rand.Read(buffer); err != nil {
			return "", err
		}
		for _, candidate := range buffer {
			if candidate >= 248 {
				continue
			}
			result[offset] = alphabet[int(candidate)%len(alphabet)]
			offset++
			if offset == len(result) {
				break
			}
		}
	}
	return "adm_" + string(result), nil
}

// Get returns the current configuration
func Get() *Config {
	mu.Lock()
	defer mu.Unlock()
	if current == nil {
		current = DefaultConfig()
	}
	return current
}

// SecretsFilePath returns the secrets.yml sibling for the active config file.
func SecretsFilePath() string {
	mu.Lock()
	defer mu.Unlock()
	if configPath != "" {
		return filepath.Join(filepath.Dir(configPath), "secrets.yml")
	}
	return filepath.Join(paths.GetDirectories().Config, "secrets.yml")
}

// Save saves the current configuration to file
func Save() error {
	mu.Lock()
	defer mu.Unlock()
	if current == nil || configPath == "" {
		return fmt.Errorf("no configuration loaded")
	}
	return saveConfig(current, configPath)
}

// SetMode validates and atomically persists the configured application mode.
func SetMode(path, value string) error {
	if value != "production" && value != "development" && value != "debug" {
		return fmt.Errorf("invalid application mode %q", value)
	}
	cfg, err := Load(path)
	if err != nil {
		return err
	}
	cfg.Server.Mode = value
	return saveConfigValue(path, []string{"server", "mode"}, value)
}

// SetUpdateBranch validates and atomically persists the configured release channel.
func SetUpdateBranch(path, value string) error {
	switch value {
	case "daily", "rolling", "dev", "development":
		value = "devel"
	case "stable", "beta", "devel":
	default:
		return fmt.Errorf("invalid update branch %q; choose stable, beta, or devel", value)
	}
	cfg, err := Load(path)
	if err != nil {
		return err
	}
	cfg.Server.Update.Branch = value
	return saveConfigValue(path, []string{"update", "branch"}, value)
}

func saveConfigValue(configPath string, keyPath []string, value interface{}) error {
	directory := filepath.Dir(configPath)
	source := configPath
	dropInDirectory := filepath.Join(directory, "server.d")
	entries, err := os.ReadDir(dropInDirectory)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect configuration drop-ins: %w", err)
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		candidate := filepath.Join(dropInDirectory, name)
		content, readErr := os.ReadFile(candidate)
		if readErr != nil {
			return fmt.Errorf("read configuration source %s: %w", candidate, readErr)
		}
		var node yaml.Node
		if yaml.Unmarshal(content, &node) == nil && len(node.Content) > 0 && yamlNodeHasPath(node.Content[0], keyPath...) {
			source = candidate
		}
	}
	content, err := os.ReadFile(source)
	if os.IsNotExist(err) {
		content = []byte("{}\n")
	} else if err != nil {
		return fmt.Errorf("read configuration source %s: %w", source, err)
	}
	if info, statErr := os.Lstat(source); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("configuration source %s is read-only through a symlink", source)
	}
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return fmt.Errorf("parse configuration source %s: %w", source, err)
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		document.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	if err := setYAMLNodePath(document.Content[0], keyPath, value); err != nil {
		return fmt.Errorf("update configuration source %s: %w", source, err)
	}
	updated, err := yaml.Marshal(&document)
	if err != nil {
		return err
	}
	return atomicWriteConfig(source, updated, 0600)
}

func setYAMLNodePath(node *yaml.Node, path []string, value interface{}) error {
	if node.Kind != yaml.MappingNode || len(path) == 0 {
		return fmt.Errorf("configuration path is not a mapping")
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value != path[0] {
			continue
		}
		if len(path) == 1 {
			encoded, err := yaml.Marshal(value)
			if err != nil {
				return err
			}
			var replacement yaml.Node
			if err := yaml.Unmarshal(encoded, &replacement); err != nil {
				return err
			}
			previous := node.Content[index+1]
			next := replacement.Content[0]
			next.HeadComment = previous.HeadComment
			next.LineComment = previous.LineComment
			next.FootComment = previous.FootComment
			node.Content[index+1] = next
			return nil
		}
		return setYAMLNodePath(node.Content[index+1], path[1:], value)
	}
	key := &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: path[0]}
	child := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	if len(path) == 1 {
		encoded, err := yaml.Marshal(value)
		if err != nil {
			return err
		}
		var replacement yaml.Node
		if err := yaml.Unmarshal(encoded, &replacement); err != nil {
			return err
		}
		child = replacement.Content[0]
	} else if err := setYAMLNodePath(child, path[1:], value); err != nil {
		return err
	}
	node.Content = append(node.Content, key, child)
	return nil
}

func removeConfigSecretInputs(configFile string) error {
	paths := [][]string{
		{"server", "token"},
		{"security", "encryption_key"},
		{"security", "encryption_key_version"},
		{"server", "security", "encryption_key"},
		{"server", "security", "encryption_key_version"},
		{"notify", "email", "smtp_password"},
		{"server", "notifications", "email", "smtp", "password"},
		{"db", "password"}, {"db", "token"}, {"db", "url"},
		{"server", "database", "password"}, {"server", "database", "token"}, {"server", "database", "url"},
		{"cache", "password"}, {"cache", "url"},
		{"server", "cache", "password"}, {"server", "cache", "url"},
		{"page", "contact", "captcha_secret_key"},
		{"server", "pages", "contact", "captcha_secret_key"},
		{"ssl", "letsencrypt", "dns_credentials"},
		{"server", "ssl", "letsencrypt", "dns_credentials"},
		{"data", "cve", "api_key"},
		{"backup", "encryption", "password"},
		{"server", "backup", "encryption_password"},
		{"metrics", "prometheus", "token"}, {"metrics", "grafana", "token"},
		{"metrics", "loki", "token", "pull"}, {"metrics", "loki", "token", "push"},
		{"metrics", "loki", "username"}, {"metrics", "loki", "password"},
	}
	for _, service := range []string{"prometheus", "grafana", "loki"} {
		paths = append(paths, []string{"server", "metrics", "auth", "tokens", service})
	}
	for _, role := range []string{"admin", "security", "abuse", "general", "dpo"} {
		for _, transport := range []string{"telegram", "discord", "slack", "generic"} {
			paths = append(paths,
				[]string{"contact", role, "webhooks_" + transport},
				[]string{"contact", role, "webhooks_" + transport + "_secret"},
				[]string{"server", "contact", role, "webhooks", transport},
				[]string{"server", "contact", role, "webhooks", transport + "_secret"},
			)
		}
	}
	files := []string{configFile}
	dropInDirectory := filepath.Join(filepath.Dir(configFile), "server.d")
	entries, err := os.ReadDir(dropInDirectory)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml") {
			continue
		}
		files = append(files, filepath.Join(dropInDirectory, entry.Name()))
	}
	for _, filename := range files {
		content, err := os.ReadFile(filename)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read configuration source %s: %w", filename, err)
		}
		var document yaml.Node
		if err := yaml.Unmarshal(content, &document); err != nil {
			continue
		}
		var source map[string]interface{}
		if err := yaml.Unmarshal(content, &source); err != nil {
			continue
		}
		if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
			continue
		}
		changed := false
		for _, keyPath := range paths {
			if isConnectionURLPath(keyPath) {
				value, exists := getYAMLPath(source, keyPath)
				if !exists || !isCredentialURL(fmt.Sprint(value)) {
					continue
				}
			}
			changed = removeConfigYAMLNodePath(document.Content[0], keyPath) || changed
		}
		for _, role := range []string{"admin", "security", "abuse", "general", "dpo"} {
			changed = removeWebhookSecretKeys(document.Content[0], []string{"contact", role}) || changed
		}
		if !changed {
			continue
		}
		info, err := os.Lstat(filename)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("configuration source %s cannot be rewritten safely", filename)
		}
		if err := atomicWriteConfig(filename+".bak", content, 0600); err != nil {
			return fmt.Errorf("back up configuration source %s: %w", filename, err)
		}
		updated, err := yaml.Marshal(&document)
		if err != nil {
			return err
		}
		if err := atomicWriteConfig(filename, updated, 0600); err != nil {
			return fmt.Errorf("rewrite configuration source %s: %w", filename, err)
		}
	}
	return nil
}

func removeConfigYAMLNodePath(node *yaml.Node, path []string) bool {
	if node == nil || node.Kind != yaml.MappingNode || len(path) == 0 {
		return false
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value != path[0] {
			continue
		}
		if len(path) == 1 {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			return true
		}
		child := node.Content[index+1]
		if !removeConfigYAMLNodePath(child, path[1:]) {
			return false
		}
		if child.Kind == yaml.MappingNode && len(child.Content) == 0 {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
		}
		return true
	}
	return false
}

func removeWebhookSecretKeys(root *yaml.Node, path []string) bool {
	node := root
	for _, segment := range path {
		if node == nil || node.Kind != yaml.MappingNode {
			return false
		}
		found := false
		for index := 0; index+1 < len(node.Content); index += 2 {
			if node.Content[index].Value == segment {
				node = node.Content[index+1]
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if node.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	for index := 0; index+1 < len(node.Content); {
		if strings.HasPrefix(node.Content[index].Value, "webhooks_") {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
			changed = true
			continue
		}
		index += 2
	}
	return changed
}

// Reset restores the server settings to project defaults while preserving secrets.yml.
func Reset(path string) error {
	cfg := DefaultConfig()
	return saveConfig(cfg, path)
}

// SeedFirstRun writes first-run environment values before the initial config load.
// Call it only when serverPath does not exist; the variables are intentionally
// ignored on subsequent starts.
func SeedFirstRun(serverPath string) error {
	if _, err := os.Stat(serverPath); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect first-run configuration: %w", err)
	}
	cfg := DefaultConfig()
	databaseType := strings.TrimSpace(os.Getenv("DB_TYPE"))
	legacyDatabaseDriver := strings.TrimSpace(os.Getenv("DATABASE_DRIVER"))
	if databaseType != "" && legacyDatabaseDriver != "" && !strings.EqualFold(databaseType, legacyDatabaseDriver) {
		log.Printf("WARN DB_TYPE overrides deprecated DATABASE_DRIVER")
	}
	if databaseType == "" {
		databaseType = legacyDatabaseDriver
	}
	if databaseType != "" {
		cfg.Server.Database.Driver = normalizeDatabaseDriver(databaseType)
	}
	if value := strings.TrimSpace(os.Getenv("DATABASE_URL")); value != "" {
		cfg.Server.Database.URL = value
		scheme := strings.ToLower(strings.SplitN(value, ":", 2)[0])
		if scheme == "libsql" || scheme == "https" {
			if databaseType != "" && normalizeDatabaseDriver(databaseType) != "libsql" {
				log.Printf("WARN DATABASE_URL scheme overrides DB_TYPE")
			}
			cfg.Server.Database.Driver = "libsql"
		} else if scheme == "file" || !strings.Contains(value, "://") {
			if databaseType != "" && normalizeDatabaseDriver(databaseType) != "sqlite" {
				log.Printf("WARN DATABASE_URL scheme overrides DB_TYPE")
			}
			cfg.Server.Database.Driver = "sqlite"
		}
	} else {
		cfg.Server.Database.Host = strings.TrimSpace(os.Getenv("DB_HOST"))
		cfg.Server.Database.Port = strings.TrimSpace(os.Getenv("DB_PORT"))
		cfg.Server.Database.Name = strings.TrimSpace(os.Getenv("DB_NAME"))
		cfg.Server.Database.Username = strings.TrimSpace(os.Getenv("DB_USER"))
		cfg.Server.Database.Password = os.Getenv("DB_PASSWORD")
		cfg.Server.Database.Token = os.Getenv("DB_TOKEN")
		if cfg.Server.Database.Driver == "sqlite" && (strings.HasPrefix(cfg.Server.Database.Host, "file:") || filepath.IsAbs(cfg.Server.Database.Host)) {
			cfg.Server.Database.URL = cfg.Server.Database.Host
			cfg.Server.Database.Host = ""
		} else if cfg.Server.Database.Driver == "libsql" && cfg.Server.Database.Host != "" {
			cfg.Server.Database.URL = cfg.Server.Database.Host
			if !strings.Contains(cfg.Server.Database.URL, "://") {
				cfg.Server.Database.URL = "libsql://" + cfg.Server.Database.URL
			}
			cfg.Server.Database.Host = ""
		}
	}
	if value := strings.TrimSpace(os.Getenv("CACHE_URL")); value != "" {
		cfg.Server.Cache.URL = value
		switch {
		case strings.HasPrefix(strings.ToLower(value), "valkey://"), strings.HasPrefix(strings.ToLower(value), "valkeys://"):
			cfg.Server.Cache.Type = "valkey"
		case strings.HasPrefix(strings.ToLower(value), "redis://"), strings.HasPrefix(strings.ToLower(value), "rediss://"):
			cfg.Server.Cache.Type = "redis"
		case strings.HasPrefix(strings.ToLower(value), "unix://"):
			cfg.Server.Cache.Type = "valkey"
		}
	} else {
		if cacheType := strings.ToLower(strings.TrimSpace(os.Getenv("CACHE_TYPE"))); cacheType != "" {
			cfg.Server.Cache.Type = cacheType
		}
		if host := strings.TrimSpace(os.Getenv("CACHE_HOST")); host != "" {
			cfg.Server.Cache.Host = host
		}
		if value := strings.TrimSpace(os.Getenv("CACHE_PORT")); value != "" {
			if port, err := strconv.Atoi(value); err == nil && port >= 0 && port <= 65535 {
				cfg.Server.Cache.Port = port
			} else {
				log.Printf("WARN invalid CACHE_PORT; using the default")
			}
		}
		if value := strings.TrimSpace(os.Getenv("CACHE_DB")); value != "" {
			if database, err := strconv.Atoi(value); err == nil && database >= 0 {
				cfg.Server.Cache.DB = database
			} else {
				log.Printf("WARN invalid CACHE_DB; using the default")
			}
		}
		cfg.Server.Cache.Username = strings.TrimSpace(os.Getenv("CACHE_USER"))
		cfg.Server.Cache.Password = os.Getenv("CACHE_PASSWORD")
	}
	if value := strings.TrimSpace(os.Getenv("I2P_ENABLED")); value != "" {
		enabled, err := ParseBool(value, cfg.Server.I2P.Enabled)
		if err != nil {
			log.Printf("WARN invalid I2P_ENABLED; using the default")
		} else {
			cfg.Server.I2P.Enabled = enabled
		}
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_HOST")); value != "" {
		cfg.Server.Notifications.Email.SMTP.Host = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_PORT")); value != "" {
		cfg.Server.Notifications.Email.SMTP.Port = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_USERNAME")); value != "" {
		cfg.Server.Notifications.Email.SMTP.Username = value
	}
	if value := strings.TrimSpace(os.Getenv("SMTP_TLS")); value != "" {
		cfg.Server.Notifications.Email.SMTP.TLS = value
	}
	cfg.Server.Notifications.Email.SMTP.Password = os.Getenv("SMTP_PASSWORD")
	cfg.Server.Notifications.Email.From.Name = os.Getenv("SMTP_FROM_NAME")
	cfg.Server.Notifications.Email.From.Email = os.Getenv("SMTP_FROM_EMAIL")
	var secretURLs = make(map[string]string)
	if isCredentialURL(cfg.Server.Database.URL) {
		secretURLs["database"] = cfg.Server.Database.URL
		cfg.Server.Database.URL = ""
	}
	if isCredentialURL(cfg.Server.Cache.URL) {
		secretURLs["cache"] = cfg.Server.Cache.URL
		cfg.Server.Cache.URL = ""
	}
	if len(secretURLs) > 0 || cfg.Server.Database.Password != "" || cfg.Server.Database.Token != "" || cfg.Server.Cache.Password != "" || cfg.Server.Notifications.Email.SMTP.Password != "" {
		secretsPath := filepath.Join(filepath.Dir(serverPath), "secrets.yml")
		if err := loadSecrets(cfg, secretsPath); err != nil {
			return fmt.Errorf("initialize first-run secrets: %w", err)
		}
		secrets, err := readYAMLMapIfExists(secretsPath)
		if err != nil {
			return fmt.Errorf("read first-run secrets: %w", err)
		}
		for name, value := range secretURLs {
			section := name
			if name == "database" {
				section = "db"
			}
			setYAMLPathOverride(secrets, []string{section, "url"}, value)
		}
		if err := writeMergedSecrets(secretsPath, secrets); err != nil {
			return fmt.Errorf("save first-run URL credentials: %w", err)
		}
		if _, exists := secretURLs["database"]; exists {
			cfg.Server.Database.URL = ""
		}
		if _, exists := secretURLs["cache"]; exists {
			cfg.Server.Cache.URL = ""
		}
	}
	if err := saveConfig(cfg, serverPath); err != nil {
		return fmt.Errorf("write first-run server configuration: %w", err)
	}

	title, tagline := os.Getenv("APPLICATION_NAME"), os.Getenv("APPLICATION_TAGLINE")
	if title == "" && tagline == "" {
		return nil
	}
	cfg.Server.Branding.Title = title
	cfg.Server.Branding.Tagline = tagline
	cfg.Server.Branding.Description = tagline
	return saveConfig(cfg, serverPath)
}

func normalizeDatabaseDriver(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "sqlite", "sqlite2", "sqlite3":
		return "sqlite"
	case "postgres", "pgsql", "postgresql":
		return "postgres"
	case "mysql", "mariadb":
		return "mysql"
	case "mssql":
		return "mssql"
	case "libsql", "turso":
		return "libsql"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

// saveConfig writes configuration to a YAML file
func saveConfig(cfg *Config, path string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("failed to create config directory: %w", err)
	}

	nodeConfig, err := generateNodeConfigYAML(cfg)
	if err != nil {
		return fmt.Errorf("encode node configuration: %w", err)
	}
	content := serverConfigHeader + "\n\n" + nodeConfig
	tmp, err := os.CreateTemp(dir, ".server.yml-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary config: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("secure temporary config: %w", err)
	}
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temporary config: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temporary config: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temporary config: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("replace config file: %w", err)
	}

	return nil
}

func generateNodeConfigYAML(cfg *Config) (string, error) {
	type nodeDatabaseConfig struct {
		Driver   string `yaml:"driver"`
		URL      string `yaml:"url,omitempty"`
		Host     string `yaml:"host,omitempty"`
		Port     string `yaml:"port,omitempty"`
		Name     string `yaml:"name,omitempty"`
		Username string `yaml:"username,omitempty"`
		SSLMode  string `yaml:"sslmode,omitempty"`
	}
	type nodeCacheConfig struct {
		Type          string `yaml:"type"`
		URL           string `yaml:"url,omitempty"`
		Host          string `yaml:"host"`
		Port          int    `yaml:"port"`
		Username      string `yaml:"username,omitempty"`
		DB            int    `yaml:"db"`
		TLS           bool   `yaml:"tls"`
		TLSSkipVerify bool   `yaml:"tls_skip_verify"`
		TLSCA         string `yaml:"tls_ca,omitempty"`
		TLSCert       string `yaml:"tls_cert,omitempty"`
		TLSKey        string `yaml:"tls_key,omitempty"`
		PoolSize      int    `yaml:"pool_size"`
		MinIdle       int    `yaml:"min_idle"`
		Timeout       string `yaml:"timeout"`
		Prefix        string `yaml:"prefix"`
		TTL           string `yaml:"ttl"`
	}
	type nodeServerConfig struct {
		Port      string `yaml:"port"`
		Address   string `yaml:"address"`
		FQDN      string `yaml:"fqdn"`
		Mode      string `yaml:"mode"`
		BaseURL   string `yaml:"baseurl"`
		PIDFile   bool   `yaml:"pidfile"`
		Daemonize bool   `yaml:"daemonize"`
	}
	type nodeNotifyEmailConfig struct {
		SMTPHost     string `yaml:"smtp_host,omitempty"`
		SMTPPort     string `yaml:"smtp_port,omitempty"`
		SMTPUsername string `yaml:"smtp_username,omitempty"`
		SMTPTLS      string `yaml:"smtp_tls,omitempty"`
		FromName     string `yaml:"from_name,omitempty"`
		FromEmail    string `yaml:"from_email,omitempty"`
	}
	databaseURL, cacheURL := cfg.Server.Database.URL, cfg.Server.Cache.URL
	if isCredentialURL(databaseURL) {
		databaseURL = ""
	}
	if isCredentialURL(cacheURL) {
		cacheURL = ""
	}
	configuration := struct {
		Server   nodeServerConfig   `yaml:"server"`
		Database nodeDatabaseConfig `yaml:"db"`
		Cache    nodeCacheConfig    `yaml:"cache"`
		Branding BrandingConfig     `yaml:"branding"`
		I2P      struct {
			Enabled bool `yaml:"enabled"`
		} `yaml:"i2p"`
		Notify struct {
			Email nodeNotifyEmailConfig `yaml:"email"`
		} `yaml:"notify"`
	}{Server: nodeServerConfig{
		Port: cfg.Server.Port, Address: cfg.Server.Address, FQDN: cfg.Server.FQDN,
		Mode: cfg.Server.Mode, BaseURL: cfg.Server.BaseURL, PIDFile: cfg.Server.PIDFile,
		Daemonize: cfg.Server.Daemonize,
	}, Database: nodeDatabaseConfig{Driver: cfg.Server.Database.Driver, URL: databaseURL, Host: cfg.Server.Database.Host, Port: cfg.Server.Database.Port, Name: cfg.Server.Database.Name, Username: cfg.Server.Database.Username, SSLMode: cfg.Server.Database.SSLMode}, Cache: nodeCacheConfig{
		Type: cfg.Server.Cache.Type, URL: cacheURL, Host: cfg.Server.Cache.Host,
		Port: cfg.Server.Cache.Port, Username: cfg.Server.Cache.Username, DB: cfg.Server.Cache.DB,
		TLS: cfg.Server.Cache.TLS, TLSSkipVerify: cfg.Server.Cache.TLSSkipVerify,
		TLSCA: cfg.Server.Cache.TLSCA, TLSCert: cfg.Server.Cache.TLSCert, TLSKey: cfg.Server.Cache.TLSKey,
		PoolSize: cfg.Server.Cache.PoolSize, MinIdle: cfg.Server.Cache.MinIdle,
		Timeout: cfg.Server.Cache.Timeout, Prefix: cfg.Server.Cache.Prefix, TTL: cfg.Server.Cache.TTL,
	}, Branding: cfg.Server.Branding, I2P: struct {
		Enabled bool `yaml:"enabled"`
	}{Enabled: cfg.Server.I2P.Enabled}, Notify: struct {
		Email nodeNotifyEmailConfig `yaml:"email"`
	}{Email: nodeNotifyEmailConfig{
		SMTPHost: cfg.Server.Notifications.Email.SMTP.Host, SMTPPort: cfg.Server.Notifications.Email.SMTP.Port,
		SMTPUsername: cfg.Server.Notifications.Email.SMTP.Username, SMTPTLS: cfg.Server.Notifications.Email.SMTP.TLS,
		FromName: cfg.Server.Notifications.Email.From.Name, FromEmail: cfg.Server.Notifications.Email.From.Email,
	}},
	}
	encoded, err := yaml.Marshal(configuration)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// generateConfigYAML generates YAML content with comments
func generateConfigYAML(cfg *Config) string {
	output := fmt.Sprintf(`# Quotes API Server Configuration

server:
  port: "%s"
  fqdn: "%s"
  address: "%s"
  baseurl: "%s"
  pidfile: %t
  daemonize: %t
  mode: "%s"
  update:
    branch: "%s"
    auto_install: %t
    defer_days: %d
    cli_min_version: "%s"
  tokens:
    max_linked: %d
    cookie_max_age: "%s"
    idle_purge_days: %d
  trusted_proxies:
    additional: %s
    client_ip_header: "%s"
  ssl:
    enabled: %t
    cert: "%s"
    key: "%s"
    min_version: "%s"
    letsencrypt:
      enabled: %t
      email: "%s"
      challenge: "%s"
      staging: %t
      dns_provider: "%s"
      dns_credentials:
%s
  backup:
    encryption:
      enabled: %t
    retention:
      max_backups: %d
      keep_weekly: %d
      keep_monthly: %d
      keep_yearly: %d
      max_total_size: "%s"
  restore:
    max_archive_size: "%s"
    max_expanded_size: "%s"
    max_files: %d
    max_path_length: %d
  compliance:
    gdpr: %t
    ccpa: %t
    hipaa: %t
    soc2: %t
    pci_dss: %t
    iso27001: %t
    fedramp: %t
    lgpd: %t
    pipeda: %t
    appi: %t
    pdpa: %t

  metrics:
    enabled: %t
    root:
      enabled: %t
    auth:
      allow_unauthenticated: %t
    include_system: %t
    include_runtime: %t
    loki:
      max_entries: %d
      max_age: "%s"

  logs:
    access_format: "%s"
    level: "%s"

  rate_limit:
    read:
      requests: %d
      window: %d
    write:
      requests: %d
      window: %d
    health:
      requests: %d
      window: %d
    strict:
      requests: %d
      window: %d
    auth_failures:
      requests: %d
      window: %d
    global_burst: %d

web-ui:
  theme: "%s"
  logo: "%s"
  favicon: "%s"
  notifications:
    enabled: %t
    announcements: %s

web-robots:
  allow: %s
  deny: %s

web-security:
  admin: "%s"
  cors: "%s"
cli:
  binary_download:
    dir: "{data_dir}/cli"
    require_auth: false
`,
		cfg.Server.Port,
		cfg.Server.FQDN,
		cfg.Server.Address,
		cfg.Server.BaseURL,
		cfg.Server.PIDFile,
		cfg.Server.Daemonize,
		cfg.Server.Mode,
		cfg.Server.Update.Branch,
		cfg.Server.Update.AutoInstall,
		cfg.Server.Update.DeferDays,
		cfg.Server.Update.CLIMinVersion,
		cfg.Server.Tokens.MaxLinked,
		cfg.Server.Tokens.CookieMaxAge,
		cfg.Server.Tokens.IdlePurgeDays,
		formatStringSlice(cfg.Server.TrustedProxies.Additional),
		cfg.Server.TrustedProxies.ClientIPHeader,
		cfg.Server.SSL.Enabled,
		cfg.Server.SSL.Cert,
		cfg.Server.SSL.Key,
		cfg.Server.SSL.MinVersion,
		cfg.Server.SSL.LetsEncrypt.Enabled,
		cfg.Server.SSL.LetsEncrypt.Email,
		cfg.Server.SSL.LetsEncrypt.Challenge,
		cfg.Server.SSL.LetsEncrypt.Staging,
		cfg.Server.SSL.LetsEncrypt.DNSProvider,
		maskedDNSCredentialsYAML(cfg.Server.SSL.LetsEncrypt.DNSCredentials),
		cfg.Server.Backup.Encryption.Enabled,
		cfg.Server.Backup.Retention.MaxBackups,
		cfg.Server.Backup.Retention.KeepWeekly,
		cfg.Server.Backup.Retention.KeepMonthly,
		cfg.Server.Backup.Retention.KeepYearly,
		cfg.Server.Backup.Retention.MaxTotalSize,
		cfg.Server.Restore.MaxArchiveSize,
		cfg.Server.Restore.MaxExpandedSize,
		cfg.Server.Restore.MaxFiles,
		cfg.Server.Restore.MaxPathLength,
		cfg.Server.Compliance.GDPR,
		cfg.Server.Compliance.CCPA,
		cfg.Server.Compliance.HIPAA,
		cfg.Server.Compliance.SOC2,
		cfg.Server.Compliance.PCIDSS,
		cfg.Server.Compliance.ISO27001,
		cfg.Server.Compliance.FedRAMP,
		cfg.Server.Compliance.LGPD,
		cfg.Server.Compliance.PIPEDA,
		cfg.Server.Compliance.APPI,
		cfg.Server.Compliance.PDPA,
		cfg.Server.Metrics.Enabled,
		cfg.Server.Metrics.Root.Enabled,
		cfg.Server.Metrics.Auth.AllowUnauthenticated,
		cfg.Server.Metrics.IncludeSystem,
		cfg.Server.Metrics.IncludeRuntime,
		cfg.Server.Metrics.Loki.MaxEntries,
		cfg.Server.Metrics.Loki.MaxAge,
		cfg.Server.Logging.AccessFormat,
		cfg.Server.Logging.Level,
		cfg.Server.RateLimit.Read.Requests,
		cfg.Server.RateLimit.Read.Window,
		cfg.Server.RateLimit.Write.Requests,
		cfg.Server.RateLimit.Write.Window,
		cfg.Server.RateLimit.Health.Requests,
		cfg.Server.RateLimit.Health.Window,
		cfg.Server.RateLimit.Strict.Requests,
		cfg.Server.RateLimit.Strict.Window,
		cfg.Server.RateLimit.AuthFailures.Requests,
		cfg.Server.RateLimit.AuthFailures.Window,
		cfg.Server.RateLimit.GlobalBurst,
		cfg.WebUI.Theme,
		cfg.WebUI.Logo,
		cfg.WebUI.Favicon,
		cfg.WebUI.Notifications.Enabled,
		formatStringSlice(cfg.WebUI.Notifications.Announcements),
		formatStringSlice(cfg.WebRobots.Allow),
		formatStringSlice(cfg.WebRobots.Deny),
		cfg.WebSecurity.Admin,
		cfg.WebSecurity.CORS,
	)
	webSettings, _ := yaml.Marshal(struct {
		Web WebConfig `yaml:"web"`
	}{Web: cfg.Web})
	return strings.Replace(output, "\nweb-ui:\n", "\n"+string(webSettings)+"\n"+formatServerSupplement(cfg)+"\nweb-ui:\n", 1)
}

// SetPublishPGPKey atomically updates the public-key exposure setting in the web area file.
func SetPublishPGPKey(configPath string, enabled bool) error {
	cfg, err := Load(configPath)
	if err != nil {
		return err
	}
	cfg.Web.Security.PublishPGPKey = enabled
	if err := saveConfigValue(configPath, []string{"web", "security", "publish_pgp_key"}, enabled); err != nil {
		return err
	}
	mu.Lock()
	if current != nil {
		current.Web.Security.PublishPGPKey = enabled
	}
	mu.Unlock()
	return nil
}

func formatServerSupplement(cfg *Config) string {
	csrf, _ := yaml.Marshal(struct {
		CSRF CSRFConfig `yaml:"csrf"`
	}{CSRF: cfg.Server.CSRF})
	geo, _ := yaml.Marshal(cfg.Server.GeoIP)
	tor, _ := yaml.Marshal(cfg.Server.Tor)
	i2p, _ := yaml.Marshal(cfg.Server.I2P)
	scheduler, _ := yaml.Marshal(cfg.Server.Scheduler)
	maintenance, _ := yaml.Marshal(cfg.Server.Maintenance)
	notificationConfig := cfg.Server.Notifications
	notificationConfig.Email.SMTP.Password = ""
	notifications, _ := yaml.Marshal(notificationConfig)
	contactSettings := cfg.Server.Contact
	for _, recipient := range []*ContactRecipientConfig{&contactSettings.Admin, &contactSettings.Security, &contactSettings.Abuse, &contactSettings.General, &contactSettings.DPO} {
		recipient.Webhooks = nil
	}
	contactYAML, _ := yaml.Marshal(contactSettings)
	healthz, _ := yaml.Marshal(cfg.Server.Healthz)
	branding, _ := yaml.Marshal(cfg.Server.Branding)
	pagesConfig := cfg.Server.Pages
	pagesConfig.Contact.CaptchaSecretKey = ""
	pages, _ := yaml.Marshal(pagesConfig)
	return indentYAML(string(csrf), 2) + "  geoip:\n" + indentYAML(string(geo), 4) + "  tor:\n" + indentYAML(string(tor), 4) + "  i2p:\n" + indentYAML(string(i2p), 4) + "  scheduler:\n" + indentYAML(string(scheduler), 4) + "  maintenance:\n" + indentYAML(string(maintenance), 4) + "  notifications:\n" + indentYAML(string(notifications), 4) + "  contact:\n" + indentYAML(string(contactYAML), 4) + "  healthz:\n" + indentYAML(string(healthz), 4) + "  branding:\n" + indentYAML(string(branding), 4) + "  pages:\n" + indentYAML(string(pages), 4)
}

func indentYAML(value string, spaces int) string {
	prefix := strings.Repeat(" ", spaces)
	lines := strings.Split(strings.TrimSuffix(value, "\n"), "\n")
	for index := range lines {
		if lines[index] != "" {
			lines[index] = prefix + lines[index]
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func maskedDNSCredentialsYAML(credentials map[string]string) string {
	if len(credentials) == 0 {
		return "        {}"
	}
	keys := make([]string, 0, len(credentials))
	for name := range credentials {
		keys = append(keys, name)
	}
	sort.Strings(keys)
	lines := make([]string, 0, len(keys))
	for _, name := range keys {
		encodedName, err := yaml.Marshal(name)
		if err != nil {
			return "        {}"
		}
		lines = append(lines, "        "+strings.TrimSpace(string(encodedName))+": \"********\"")
	}
	return strings.Join(lines, "\n")
}

func formatStringSlice(s []string) string {
	if len(s) == 0 {
		return "[]"
	}
	result := "["
	for i, v := range s {
		if i > 0 {
			result += ", "
		}
		result += fmt.Sprintf("\"%s\"", v)
	}
	result += "]"
	return result
}

// GetTheme returns the current theme
func GetTheme() string {
	cfg := Get()
	return cfg.WebUI.Theme
}

// GetCORS returns the CORS setting
func GetCORS() string {
	cfg := Get()
	return cfg.WebSecurity.CORS
}
