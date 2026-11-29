package logging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	KindAccess   = "access"
	KindServer   = "server"
	KindError    = "error"
	KindApp      = "app"
	KindAuth     = "auth"
	KindAudit    = "audit"
	KindSecurity = "security"
	KindDebug    = "debug"
)

var kinds = []string{KindAccess, KindServer, KindError, KindApp, KindAuth, KindAudit, KindSecurity, KindDebug}

type KindConfig struct {
	Enabled  *bool
	Filename string
	Format   string
	Custom   string
	Rotate   string
	Keep     string
	Compress bool
}

// Config is the logging-only view of server.logs. The caller maps its
// application configuration into this type before opening the subsystem.
type Config struct {
	Directory   string
	ProjectName string
	Hostname    string
	Level       string
	Defaults    KindConfig
	Logs        map[string]KindConfig
}

type Logger struct {
	mu          sync.Mutex
	config      Config
	files       map[string]*logFile
	auditPrev   string
	auditBroken bool
	auditReason string
	auditLine   int
	auditReset  bool
	stop        chan struct{}
	done        chan struct{}
	closeOnce   sync.Once
}

var auditMirrorState struct {
	sync.Mutex
	write   func(AuditRecord) error
	pending []AuditRecord
	buffer  bool
}

// BufferAuditUntilMirror queues audit events during server startup.
func BufferAuditUntilMirror() {
	auditMirrorState.Lock()
	auditMirrorState.buffer = true
	auditMirrorState.Unlock()
}

// SetAuditMirror installs the best-effort queryable mirror for audit events.
// Events written before database initialization are flushed when the mirror is set.
func SetAuditMirror(write func(AuditRecord) error) error {
	auditMirrorState.Lock()
	defer auditMirrorState.Unlock()
	if write == nil {
		auditMirrorState.write = nil
		auditMirrorState.pending = nil
		auditMirrorState.buffer = false
		return nil
	}
	auditMirrorState.write = write
	auditMirrorState.buffer = false
	for _, record := range auditMirrorState.pending {
		if err := write(record); err != nil {
			return err
		}
	}
	auditMirrorState.pending = nil
	return nil
}

// AuditMirrorConfigured reports whether Logger.Audit has a database mirror.
func AuditMirrorConfigured() bool {
	auditMirrorState.Lock()
	defer auditMirrorState.Unlock()
	return auditMirrorState.write != nil
}

func mirrorAudit(record AuditRecord) error {
	auditMirrorState.Lock()
	defer auditMirrorState.Unlock()
	if record.Event == "audit.mirror_failed" {
		return nil
	}
	if auditMirrorState.write == nil && auditMirrorState.buffer {
		auditMirrorState.pending = append(auditMirrorState.pending, record)
	}
	if auditMirrorState.write == nil {
		return nil
	}
	return auditMirrorState.write(record)
}

type Event struct {
	Time    time.Time
	Level   string
	Message string
	Fields  map[string]any
}

type AccessEvent struct {
	Time       time.Time
	RemoteIP   string
	Method     string
	Path       string
	Query      string
	Status     int
	Bytes      int64
	Latency    time.Duration
	UserAgent  string
	Referer    string
	RequestID  string
	FQDN       string
	Protocol   string
	TLSVersion string
	Country    string
	ASN        string
}

type Actor struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	IP   string `json:"ip,omitempty"`
}

type Target struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

type AuditRecord struct {
	ID       string         `json:"id"`
	Time     string         `json:"time"`
	Event    string         `json:"event"`
	Category string         `json:"category"`
	Severity string         `json:"severity"`
	Actor    Actor          `json:"actor"`
	Target   *Target        `json:"target,omitempty"`
	Details  map[string]any `json:"details,omitempty"`
	Reason   string         `json:"reason,omitempty"`
	Source   string         `json:"source,omitempty"`
	Result   string         `json:"result"`
	Prev     string         `json:"prev"`
}

var ansiPattern = regexp.MustCompile(`\x1b(?:\[[0-?]*[ -/]*[@-~]|\][^\x07]*(?:\x07|\x1b\\))`)
var credentialPattern = regexp.MustCompile(`(?i)((?:password|token|secret|api[_-]?key|authorization)\s*[=:]\s*)[^\s,;&]+`)
var bearerPattern = regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/-]+=*`)
var emailPattern = regexp.MustCompile(`([A-Za-z0-9.!#$%&'*+/=?^_` + "`" + `{|}~-]+)@([A-Za-z0-9.-]+\.[A-Za-z]{2,})`)

// Open creates the configured files, fixes their private modes, verifies the
// existing audit chain, and starts a low-frequency rotation check.
func Open(config Config) (*Logger, error) {
	if strings.TrimSpace(config.Directory) == "" {
		return nil, errors.New("log directory is required")
	}
	if config.ProjectName == "" {
		config.ProjectName = "application"
	}
	if config.Hostname == "" {
		config.Hostname, _ = os.Hostname()
	}
	if config.Level == "" {
		config.Level = "info"
	}
	config.Level = strings.ToLower(config.Level)
	if !validLevel(config.Level) {
		return nil, fmt.Errorf("invalid log level %q", config.Level)
	}
	if err := os.MkdirAll(config.Directory, 0750); err != nil {
		return nil, fmt.Errorf("create log directory: %w", err)
	}
	if err := os.Chmod(config.Directory, 0750); err != nil {
		return nil, fmt.Errorf("secure log directory: %w", err)
	}
	l := &Logger{config: config, files: make(map[string]*logFile), stop: make(chan struct{}), done: make(chan struct{})}
	go l.rotationLoop()
	for _, kind := range kinds {
		cfg, err := effectiveKindConfig(kind, inheritKindConfig(config.Defaults, config.Logs[kind]))
		if err != nil {
			_ = l.Close()
			return nil, err
		}
		if !enabled(cfg) {
			continue
		}
		f, err := openLogFile(config.Directory, kind, cfg)
		if err != nil {
			_ = l.Close()
			return nil, err
		}
		l.files[kind] = f
	}
	if file := l.files[KindAudit]; file != nil {
		if err := l.verifyAuditChain(file); err != nil {
			_ = l.Close()
			return nil, err
		}
	}
	if l.auditReset {
		_ = l.Log(KindServer, Event{Level: "info", Message: "audit chain reset"})
	}
	if l.auditBroken {
		details := map[string]any{"file": "audit.log", "reason": l.auditReason}
		if l.auditLine > 0 {
			details["line"] = l.auditLine
		}
		_ = l.Audit(AuditRecord{Event: "security.audit_chain_broken", Category: "security", Severity: "critical", Actor: Actor{Type: "system"}, Details: details, Result: "failure"})
	}
	return l, nil
}

func inheritKindConfig(defaults, specific KindConfig) KindConfig {
	if specific.Filename == "" {
		specific.Filename = defaults.Filename
	}
	if specific.Format == "" {
		specific.Format = defaults.Format
	}
	if specific.Custom == "" {
		specific.Custom = defaults.Custom
	}
	if specific.Rotate == "" {
		specific.Rotate = defaults.Rotate
	}
	if specific.Keep == "" {
		specific.Keep = defaults.Keep
	}
	if specific.Enabled == nil {
		specific.Enabled = defaults.Enabled
	}
	if !specific.Compress {
		specific.Compress = defaults.Compress
	}
	return specific
}

func effectiveKindConfig(kind string, cfg KindConfig) (KindConfig, error) {
	formatDefaults := map[string]string{
		KindAccess: "apache", KindServer: "text", KindError: "text", KindApp: "logfmt",
		KindAuth: "syslog", KindAudit: "json", KindSecurity: "fail2ban", KindDebug: "text",
	}
	if cfg.Filename == "" {
		cfg.Filename = kind + ".log"
	}
	if filepath.Base(cfg.Filename) != cfg.Filename || cfg.Filename == "." || cfg.Filename == ".." || strings.ContainsAny(cfg.Filename, `/\\`) {
		return cfg, fmt.Errorf("invalid %s log filename", kind)
	}
	if cfg.Format == "" {
		cfg.Format = formatDefaults[kind]
	}
	cfg.Format = strings.ToLower(cfg.Format)
	if err := validateFormat(kind, cfg.Format); err != nil {
		return cfg, err
	}
	if cfg.Rotate == "" {
		cfg.Rotate = "weekly,50MB"
		if kind == KindAccess {
			cfg.Rotate = "monthly"
		}
		if kind == KindAudit {
			cfg.Rotate = "daily"
		}
	}
	if cfg.Keep == "" {
		cfg.Keep = "none"
	}
	if err := validateRotation(cfg.Rotate); err != nil {
		return cfg, fmt.Errorf("invalid %s rotation: %w", kind, err)
	}
	if err := validateRetention(cfg.Keep); err != nil {
		return cfg, fmt.Errorf("invalid %s retention: %w", kind, err)
	}
	if cfg.Enabled == nil {
		value := kind != KindDebug
		cfg.Enabled = &value
	}
	return cfg, nil
}

func validateRotation(policy string) error {
	parts := strings.Split(policy, ",")
	if len(parts) > 2 {
		return fmt.Errorf("expected time and/or size policy")
	}
	validTime := map[string]bool{"never": true, "daily": true, "weekly": true, "monthly": true, "yearly": true}
	for _, part := range parts {
		part = strings.TrimSpace(strings.ToLower(part))
		if !validTime[part] && parseBytes(part) == 0 {
			return fmt.Errorf("unsupported policy %q", part)
		}
	}
	return nil
}

func validateRetention(value string) error {
	if value == "none" || value == "forever" {
		return nil
	}
	if count, err := strconv.Atoi(value); err == nil && count >= 0 {
		return nil
	}
	if len(value) < 2 {
		return fmt.Errorf("unsupported retention %q", value)
	}
	count, err := strconv.Atoi(value[:len(value)-1])
	if err != nil || count < 1 {
		return fmt.Errorf("unsupported retention %q", value)
	}
	switch value[len(value)-1] {
	case 'd', 'w', 'm':
		return nil
	default:
		return fmt.Errorf("unsupported retention %q", value)
	}
}

func validateFormat(kind, format string) error {
	allowed := map[string][]string{
		KindAccess:   {"apache", "nginx", "json", "custom"},
		KindServer:   {"text", "json"},
		KindError:    {"text", "json"},
		KindApp:      {"logfmt", "json"},
		KindAuth:     {"syslog", "json"},
		KindAudit:    {"json"},
		KindSecurity: {"fail2ban", "syslog", "cef", "json", "text"},
		KindDebug:    {"text", "json"},
	}
	for _, valid := range allowed[kind] {
		if format == valid {
			return nil
		}
	}
	return fmt.Errorf("unsupported %s log format %q", kind, format)
}

func enabled(cfg KindConfig) bool { return cfg.Enabled == nil || *cfg.Enabled }

// Log writes an application event to its kind. Error-level server events are
// also copied to error.log.
func (l *Logger) Log(kind string, event Event) error {
	if l == nil {
		return nil
	}
	if !knownKind(kind) {
		return fmt.Errorf("unknown log kind %q", kind)
	}
	if event.Time.IsZero() {
		event.Time = time.Now()
	}
	if event.Level == "" {
		event.Level = "info"
	}
	level := strings.ToLower(event.Level)
	if !validLevel(level) {
		return fmt.Errorf("invalid log level %q", event.Level)
	}
	if kind == KindError && level != "error" && level != "critical" {
		return nil
	}
	if !levelEnabled(level, l.config.Level) {
		return nil
	}
	line, err := encodeEvent(kind, l.config, event)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.writeLocked(kind, line); err != nil {
		return err
	}
	if kind == KindServer && level == "error" {
		errorLine, err := encodeEvent(KindError, l.config, event)
		if err != nil {
			return err
		}
		return l.writeLocked(KindError, errorLine)
	}
	return nil
}

func knownKind(kind string) bool {
	for _, candidate := range kinds {
		if kind == candidate {
			return true
		}
	}
	return false
}

// Access writes an HTTP request in the configured access format. Successful
// health checks are suppressed in every mode. It returns whether the request
// was emitted, allowing callers to apply the same rule to console output.
func (l *Logger) Access(event AccessEvent) (bool, error) {
	if l == nil {
		return false, nil
	}
	if event.Time.IsZero() {
		event.Time = time.Now()
	}
	if successfulHealth(event) {
		return false, nil
	}
	if event.RemoteIP == "" {
		event.RemoteIP = "-"
	}
	if event.Method == "" {
		event.Method = "-"
	}
	path := event.Path
	if event.Query != "" {
		path += "?" + event.Query
	}
	fields := accessFields(event, path)
	format := l.kindFormat(KindAccess)
	line, err := encodeAccess(format, l.config.Logs[KindAccess].Custom, event, fields)
	if err != nil {
		return false, err
	}
	l.mu.Lock()
	err = l.writeLocked(KindAccess, line)
	l.mu.Unlock()
	if err != nil {
		return false, err
	}
	if isHealthPath(event.Path) && event.Status >= 400 {
		_ = l.Log(KindError, Event{Time: event.Time, Level: "error", Message: "health check failed", Fields: fields})
	}
	return true, nil
}

// ShouldLogAccess reports whether a request should produce request-log output.
// It is safe to call before emitting a matching console request line.
func (l *Logger) ShouldLogAccess(event AccessEvent) bool { return !successfulHealth(event) }

func (l *Logger) kindFormat(kind string) string {
	if cfg, ok := l.config.Logs[kind]; ok && cfg.Format != "" {
		return strings.ToLower(cfg.Format)
	}
	defaults := map[string]string{KindAccess: "apache", KindServer: "text", KindError: "text", KindApp: "logfmt", KindAuth: "syslog", KindAudit: "json", KindSecurity: "fail2ban", KindDebug: "text"}
	return defaults[kind]
}

func successfulHealth(event AccessEvent) bool {
	return event.Status >= 200 && event.Status < 300 && strings.EqualFold(event.Method, "GET") && isHealthPath(event.Path)
}

func isHealthPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	return path == "/server/healthz" || path == "/api/healthz" || path == "/healthz" || strings.HasSuffix(path, "/server/healthz")
}

func accessFields(event AccessEvent, path string) map[string]any {
	return map[string]any{
		"remote_ip": event.RemoteIP, "method": event.Method, "path": path, "query": event.Query,
		"status": event.Status, "bytes": event.Bytes, "latency": event.Latency.String(), "latency_ms": float64(event.Latency) / float64(time.Millisecond),
		"user_agent": event.UserAgent, "referer": event.Referer, "request_id": event.RequestID, "fqdn": event.FQDN,
		"protocol": event.Protocol, "tls_version": event.TLSVersion, "country": event.Country, "asn": event.ASN,
	}
}

func encodeEvent(kind string, config Config, event Event) (string, error) {
	format := config.Logs[kind].Format
	if format == "" {
		format = defaultFormat(kind)
	}
	message := sanitize(event.Message)
	fields := sanitizeMap(event.Fields, true)
	timestamp := event.Time.Format(time.RFC3339Nano)
	level := strings.ToUpper(event.Level)
	switch format {
	case "json":
		object := map[string]any{"time": timestamp, "level": level, "msg": message}
		for key, value := range fields {
			object[key] = value
		}
		encoded, err := json.Marshal(object)
		return string(encoded), err
	case "text":
		return sanitize(event.Time.Format("2006-01-02T15:04:05-07:00") + " [" + level + "] " + message), nil
	case "logfmt":
		values := map[string]any{"time": timestamp, "level": level, "msg": message}
		for key, value := range fields {
			values[key] = value
		}
		return formatLogfmt(values), nil
	case "syslog":
		if kind == KindAuth {
			return formatRFC3164(config, event.Time, message, fields), nil
		}
		return formatRFC5424(config, event.Time, level, message, fields), nil
	case "fail2ban":
		line := event.Time.Format("2006-01-02T15:04:05-07:00") + " [security] " + message
		if len(fields) > 0 {
			line += " " + formatLogfmt(fields)
		}
		return sanitize(line), nil
	case "cef":
		return formatCEF(config, event.Time, level, message, fields), nil
	case "custom":
		return formatCustom(config.Logs[kind].Custom, event.Time, fields), nil
	default:
		return "", fmt.Errorf("unsupported log format %q", format)
	}
}

func defaultFormat(kind string) string {
	if kind == KindAccess {
		return "apache"
	}
	if kind == KindApp {
		return "logfmt"
	}
	if kind == KindAuth {
		return "syslog"
	}
	if kind == KindAudit {
		return "json"
	}
	if kind == KindSecurity {
		return "fail2ban"
	}
	return "text"
}

func formatAccessJSON(event AccessEvent, fields map[string]any) (string, error) {
	value := map[string]any{"ip": event.RemoteIP, "time": event.Time.UTC().Format(time.RFC3339Nano), "method": event.Method, "path": fields["path"], "status": event.Status, "size": event.Bytes, "ua": event.UserAgent}
	encoded, err := json.Marshal(value)
	return string(encoded), err
}

func encodeAccess(format, custom string, event AccessEvent, fields map[string]any) (string, error) {
	date := event.Time.Format("02/Jan/2006:15:04:05 -0700")
	path := stringField(fields, "path")
	method := stringField(fields, "method")
	remote := stringField(fields, "remote_ip")
	if format == "json" {
		return formatAccessJSON(event, fields)
	}
	if format == "custom" {
		return formatCustom(custom, event.Time, fields), nil
	}
	line := fmt.Sprintf("%s - - [%s] %s %d %d", remote, date, quote(method+" "+path+" "+event.Protocol), event.Status, event.Bytes)
	if format == "apache" {
		line += " " + quote(stringField(fields, "referer")) + " " + quote(stringField(fields, "user_agent"))
	}
	return sanitize(line), nil
}

func formatLogfmt(fields map[string]any) string {
	keys := make([]string, 0, len(fields))
	for key := range fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value := fmt.Sprint(fields[key])
		if strings.ContainsAny(value, " =\t\"\\") {
			encoded, _ := json.Marshal(value)
			value = string(encoded)
		}
		parts = append(parts, key+"="+sanitize(value))
	}
	return strings.Join(parts, " ")
}

func formatRFC3164(config Config, at time.Time, message string, fields map[string]any) string {
	program := config.ProjectName
	if program == "" {
		program = "application"
	}
	pid := os.Getpid()
	result := stringField(fields, "result")
	if result != "success" {
		result = "fail"
	}
	values := cloneMap(fields)
	values["result"] = result
	return sanitize(fmt.Sprintf("%s %s %s[%d]: auth: %s %s", at.Local().Format("Jan _2 15:04:05"), config.Hostname, program, pid, message, formatLogfmt(values)))
}

func formatRFC5424(config Config, at time.Time, level, message string, fields map[string]any) string {
	program := config.ProjectName
	if program == "" {
		program = "application"
	}
	severity := map[string]int{"debug": 7, "info": 6, "warn": 4, "error": 3, "critical": 2}[strings.ToLower(level)]
	return sanitize(fmt.Sprintf("<%d>1 %s %s %s %d - - %s %s", 16+severity, at.UTC().Format(time.RFC3339Nano), config.Hostname, program, os.Getpid(), message, formatLogfmt(fields)))
}

func formatCEF(config Config, at time.Time, level, message string, fields map[string]any) string {
	severity := map[string]int{"debug": 1, "info": 3, "warn": 6, "error": 8, "critical": 10}[strings.ToLower(level)]
	program := strings.ReplaceAll(config.ProjectName, "|", "\\|")
	name := strings.ReplaceAll(message, "|", "\\|")
	values := cloneMap(fields)
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var extension []string
	for _, key := range keys {
		value := strings.ReplaceAll(fmt.Sprint(values[key]), "=", "\\=")
		extension = append(extension, key+"="+value)
	}
	return sanitize(fmt.Sprintf("CEF:0|apimgr|%s|1|%s|%s|%d|rt=%d %s", program, strings.ReplaceAll(message, " ", "_"), name, severity, at.UnixMilli(), strings.Join(extension, " ")))
}

func formatCustom(template string, at time.Time, values map[string]any) string {
	if template == "" {
		return sanitize(at.Format(time.RFC3339) + " " + stringField(values, "method") + " " + stringField(values, "path"))
	}
	result := template
	for key, value := range values {
		result = strings.ReplaceAll(result, "{"+key+"}", fmt.Sprint(value))
	}
	result = strings.ReplaceAll(result, "{time}", at.Format("15:04:05"))
	result = strings.ReplaceAll(result, "{date}", at.Format("2006-01-02"))
	result = strings.ReplaceAll(result, "{datetime}", at.Format("2006-01-02T15:04:05-07:00"))
	return sanitize(result)
}

func cloneMap(values map[string]any) map[string]any {
	result := make(map[string]any, len(values))
	for key, value := range values {
		result[key] = value
	}
	return result
}

func stringField(values map[string]any, key string) string {
	if value, ok := values[key]; ok {
		return fmt.Sprint(value)
	}
	return "-"
}

func quote(value string) string {
	value = strings.ReplaceAll(sanitize(value), `"`, `\"`)
	return `"` + value + `"`
}

func sanitize(value string) string {
	value = ansiPattern.ReplaceAllString(value, "")
	var result strings.Builder
	for _, r := range value {
		if r == '\n' || r == '\r' {
			result.WriteByte(' ')
			continue
		}
		if r < 0x20 || r > 0x7e {
			continue
		}
		result.WriteRune(r)
	}
	return credentialPattern.ReplaceAllString(bearerPattern.ReplaceAllString(result.String(), "$1[REDACTED]"), "$1[REDACTED]")
}

func sanitizeMap(values map[string]any, maskEmails bool) map[string]any {
	result := make(map[string]any, len(values))
	for key, value := range values {
		lower := strings.ToLower(key)
		if lower == "tokens" {
			safeCount := false
			switch count := value.(type) {
			case int:
				safeCount = count >= 0
			case int64:
				safeCount = count >= 0
			case float64:
				safeCount = count >= 0 && count == float64(int64(count))
			}
			if safeCount {
				result[key] = value
				continue
			}
		}
		if strings.HasSuffix(lower, "token_id") || lower == "token_id" {
			id := fmt.Sprint(value)
			if len(id) > 13 {
				id = id[:13] + "..."
			}
			result[key] = sanitize(id)
			continue
		}
		if strings.Contains(lower, "password") || strings.Contains(lower, "secret") || strings.Contains(lower, "token") || strings.Contains(lower, "private_key") || strings.Contains(lower, "api_key") || lower == "authorization" || strings.Contains(lower, "credential") {
			result[key] = "[REDACTED]"
			continue
		}
		switch typed := value.(type) {
		case map[string]any:
			result[key] = sanitizeMap(typed, maskEmails)
		case []any:
			items := make([]any, len(typed))
			for index, item := range typed {
				if nested, ok := item.(map[string]any); ok {
					items[index] = sanitizeMap(nested, maskEmails)
				} else {
					items[index] = sanitize(fmt.Sprint(item))
				}
			}
			result[key] = items
		case string:
			if maskEmails {
				typed = emailPattern.ReplaceAllStringFunc(typed, maskEmail)
			}
			result[key] = sanitize(typed)
		default:
			result[key] = value
		}
	}
	return result
}

func maskEmail(address string) string {
	parts := strings.SplitN(address, "@", 2)
	if len(parts) != 2 {
		return "[REDACTED_EMAIL]"
	}
	return "***@" + parts[1]
}

func validLevel(level string) bool {
	switch strings.ToLower(level) {
	case "debug", "info", "warn", "error", "critical":
		return true
	default:
		return false
	}
}

func levelEnabled(level, configured string) bool {
	order := map[string]int{"debug": 0, "info": 1, "warn": 2, "error": 3, "critical": 4}
	return order[strings.ToLower(level)] >= order[strings.ToLower(configured)]
}

type lineWriter struct {
	logger *Logger
	buffer bytes.Buffer
	mu     sync.Mutex
}

func (w *lineWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(data)
	for _, b := range data {
		if b == '\n' {
			if err := w.flushLine(); err != nil {
				return n, err
			}
			continue
		}
		w.buffer.WriteByte(b)
	}
	return n, nil
}

func (w *lineWriter) flushLine() error {
	line := sanitize(w.buffer.String())
	w.buffer.Reset()
	if line == "" {
		return nil
	}
	level := "info"
	message := line
	for _, prefix := range []struct{ text, level string }{{"ERROR", "error"}, {"WARN", "warn"}, {"DEBUG", "debug"}, {"INFO", "info"}} {
		if strings.Contains(strings.ToUpper(line), prefix.text) {
			level = prefix.level
			break
		}
	}
	return w.logger.Log(KindServer, Event{Level: level, Message: message})
}

// Writer adapts the standard library logger to server.log. It copies error
// level records to error.log and preserves thread-safe line framing.
func (l *Logger) Writer() io.Writer { return &lineWriter{logger: l} }

// Close stops periodic rotation and closes every configured file.
func (l *Logger) Close() error {
	if l == nil {
		return nil
	}
	var closeErr error
	l.closeOnce.Do(func() {
		if l.stop != nil {
			close(l.stop)
			<-l.done
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		for _, file := range l.files {
			if err := file.close(); err != nil && closeErr == nil {
				closeErr = err
			}
		}
	})
	return closeErr
}
