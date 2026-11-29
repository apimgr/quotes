package notification

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
)

var variablePattern = regexp.MustCompile(`\{([a-z][a-z0-9_]*)\}`)
var templateNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`)

var templateVariables = map[string][]string{
	"security_alert":         {"event", "ip", "details"},
	"security_report_status": {"tracking_id", "status"},
	"backup_complete":        {"filename", "size"},
	"backup_failed":          {"filename", "error"},
	"ssl_expiring":           {"expires_in", "expiry_date"},
	"ssl_renewed":            {"valid_until"},
	"ssl_renewal_failed":     {"error", "expires_in", "expiry_date", "next_retry"},
	"scheduler_error":        {"task_name", "error", "next_run"},
	"startup":                {"hostname", "version", "mode"},
	"shutdown":               {"hostname", "version", "mode", "reason"},
	"disk_low":               {"path", "used_percent", "free", "threshold_percent"},
	"database_error":         {"error", "since"},
	"maintenance_notice":     {"event", "reason", "duration", "attempts", "action"},
	"update_available":       {"new_version", "version", "channel"},
	"update_installed":       {"previous_version", "new_version"},
	"update_failed":          {"version", "error"},
	"update_staged":          {"staged_version"},
	"test":                   {},
}

var globalTemplateVariables = []string{"app_name", "app_url", "fqdn", "onion_url", "onion_address", "i2p_url", "i2p_address", "notification_reply_to", "timestamp", "year"}

type Preview struct {
	Name    string
	Subject string
	Body    string
}

func TemplateNames() []string {
	names := make([]string, 0, len(templateVariables))
	for name := range templateVariables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func PreviewTemplates(configDir string, sample map[string]string, languages ...string) ([]Preview, []error) {
	language := "en"
	if len(languages) > 0 && i18n.Normalize(languages[0]) != "" {
		language = i18n.Normalize(languages[0])
	}
	previews := make([]Preview, 0, len(templateVariables))
	problems := make([]error, 0)
	data := make(map[string]string, len(sample)+len(globalTemplateVariables))
	for _, key := range globalTemplateVariables {
		data[key] = "sample"
	}
	for key, value := range sample {
		data[key] = value
	}
	for _, name := range TemplateNames() {
		content, err := loadTemplate(configDir, name, language)
		if err != nil {
			problems = append(problems, errors.New(localizedTemplateIssue(language, name, err)))
			continue
		}
		parsed, err := parseTemplate(name, content)
		if err != nil {
			problems = append(problems, errors.New(localizedTemplateIssue(language, name, err)))
			continue
		}
		subject, body := substitute(parsed.subject, data), substitute(parsed.body, data)
		if strings.TrimSpace(subject) == "" {
			problems = append(problems, errors.New(localizedTemplateIssue(language, name, errors.New("subject cannot be empty"))))
			continue
		}
		if strings.TrimSpace(body) == "" {
			problems = append(problems, errors.New(localizedTemplateIssue(language, name, errors.New("body cannot be empty"))))
			continue
		}
		previews = append(previews, Preview{Name: name, Subject: subject, Body: body})
	}
	return previews, problems
}

func (n *Notifier) Render(name string, values map[string]string) (Message, error) {
	if !templateNamePattern.MatchString(name) {
		return Message{}, errors.New(i18n.Translate(cfgLanguage(n), "email.errors.invalid_name"))
	}
	if _, ok := templateVariables[name]; !ok {
		return Message{}, errors.New(i18n.Format(cfgLanguage(n), "email.errors.unknown_template", map[string]string{"name": name}))
	}
	cfg := n.configSnapshot()
	content, err := loadTemplate(cfg.ConfigDir, name, cfg.Language)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return Message{}, errors.New(localizedTemplateIssue(cfg.Language, name, err))
		}
		n.logger("warn", "email.template_invalid", map[string]string{"template": name, "error": safeError(err)})
		content, err = localizedEmbeddedTemplate(name, cfg.Language)
		if err != nil {
			return Message{}, errors.New(localizedTemplateIssue(cfg.Language, name, err))
		}
	}
	parsed, err := parseTemplate(name, content)
	if err != nil {
		n.logger("warn", "email.template_invalid", map[string]string{"template": name, "error": safeError(err)})
		content, err = localizedEmbeddedTemplate(name, cfg.Language)
		if err != nil {
			return Message{}, errors.New(localizedTemplateIssue(cfg.Language, name, err))
		}
		parsed, err = parseTemplate(name, content)
		if err != nil {
			return Message{}, errors.New(localizedTemplateIssue(cfg.Language, name, err))
		}
	}
	data := map[string]string{
		"app_name": cfg.AppName, "app_url": cfg.AppURL, "fqdn": cfg.FQDN, "onion_url": cfg.OnionURL, "onion_address": cfg.OnionAddress, "i2p_url": cfg.I2PURL, "i2p_address": cfg.I2PAddress, "notification_reply_to": cfg.ReplyTo, "timestamp": emailNow(cfg).Format(time.RFC1123Z), "year": fmt.Sprintf("%d", emailNow(cfg).Year()),
	}
	for key, value := range values {
		data[key] = value
	}
	message := Message{ReplyTo: cfg.ReplyTo, Subject: substitute(parsed.subject, data), Plain: substitute(parsed.body, data)}
	if strings.TrimSpace(message.Plain) == "" {
		return Message{}, errors.New(i18n.Translate(cfg.Language, "email.errors.body_empty"))
	}
	message.HTML = plainTextHTML(message.Plain)
	return message, nil
}

func (n *Notifier) ValidateTemplates(sample map[string]string) []error {
	errorsFound := make([]error, 0)
	cfg := n.configSnapshot()
	for name := range templateVariables {
		content, err := loadTemplate(cfg.ConfigDir, name, cfg.Language)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			errorsFound = append(errorsFound, errors.New(localizedTemplateIssue(cfg.Language, name, err)))
			continue
		}
		if errors.Is(err, fs.ErrNotExist) {
			content, err = localizedEmbeddedTemplate(name, cfg.Language)
			if err != nil {
				errorsFound = append(errorsFound, errors.New(localizedTemplateIssue(cfg.Language, name, err)))
				continue
			}
		}
		parsed, err := parseTemplate(name, content)
		if err != nil {
			errorsFound = append(errorsFound, errors.New(localizedTemplateIssue(cfg.Language, name, err)))
			continue
		}
		data := make(map[string]string, len(sample)+len(globalTemplateVariables))
		for _, key := range globalTemplateVariables {
			data[key] = "sample"
		}
		for key, value := range sample {
			data[key] = value
		}
		if strings.TrimSpace(substitute(parsed.subject, data)) == "" {
			errorsFound = append(errorsFound, errors.New(localizedTemplateIssue(cfg.Language, name, errors.New("subject cannot be empty"))))
		}
		if strings.TrimSpace(substitute(parsed.body, data)) == "" {
			errorsFound = append(errorsFound, errors.New(localizedTemplateIssue(cfg.Language, name, errors.New("body cannot be empty"))))
		}
	}
	sort.Slice(errorsFound, func(i, j int) bool { return errorsFound[i].Error() < errorsFound[j].Error() })
	return errorsFound
}

func (n *Notifier) ResetTemplate(name string) error {
	if !templateNamePattern.MatchString(name) {
		return errors.New(i18n.Translate(cfgLanguage(n), "email.errors.invalid_name"))
	}
	if _, ok := templateVariables[name]; !ok {
		return errors.New(i18n.Format(cfgLanguage(n), "email.errors.unknown_template", map[string]string{"name": name}))
	}
	cfg := n.configSnapshot()
	path := filepath.Join(cfg.ConfigDir, "template", "email", name+".txt")
	if cfg.ConfigDir == "" {
		return errors.New(i18n.Translate(cfg.Language, "email.errors.config_directory_empty"))
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return errors.New(i18n.Format(cfg.Language, "email.errors.reset_failed", map[string]string{"name": name}))
	}
	return nil
}

func loadTemplate(configDir, name, language string) ([]byte, error) {
	if configDir != "" {
		path := filepath.Join(configDir, "template", "email", name+".txt")
		content, err := os.ReadFile(path)
		if err == nil {
			return content, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("read custom email template: %w", err)
		}
	}
	return localizedEmbeddedTemplate(name, language)
}

type parsedTemplate struct{ subject, body string }

func parseTemplate(name string, content []byte) (parsedTemplate, error) {
	text := strings.ReplaceAll(string(content), "\r\n", "\n")
	lines := strings.Split(text, "\n")
	if len(lines) < 3 || !strings.HasPrefix(lines[0], "Subject: ") || lines[1] != "---" {
		return parsedTemplate{}, errors.New("invalid template syntax at line 1")
	}
	subject := strings.TrimSpace(strings.TrimPrefix(lines[0], "Subject: "))
	body := strings.TrimSpace(strings.Join(lines[2:], "\n"))
	if subject == "" {
		return parsedTemplate{}, errors.New("subject cannot be empty")
	}
	if body == "" {
		return parsedTemplate{}, errors.New("body cannot be empty")
	}
	if strings.ContainsAny(subject, "\r\n") {
		return parsedTemplate{}, errors.New("template subject contains a newline")
	}
	allowed := make(map[string]bool, len(globalTemplateVariables)+len(templateVariables[name]))
	for _, key := range globalTemplateVariables {
		allowed[key] = true
	}
	for _, key := range templateVariables[name] {
		allowed[key] = true
	}
	for _, part := range [][]byte{[]byte(subject), []byte(body)} {
		for _, match := range variablePattern.FindAllSubmatch(part, -1) {
			key := string(match[1])
			if !allowed[key] {
				return parsedTemplate{}, fmt.Errorf("unknown variable: {%s}", key)
			}
		}
		withoutValid := variablePattern.ReplaceAll(part, nil)
		if bytes.Contains(withoutValid, []byte("{")) || bytes.Contains(withoutValid, []byte("}")) {
			return parsedTemplate{}, errors.New("invalid template syntax")
		}
	}
	return parsedTemplate{subject: subject, body: body}, nil
}

func localizedEmbeddedTemplate(name, language string) ([]byte, error) {
	if _, ok := templateVariables[name]; !ok {
		return nil, fmt.Errorf("unknown email template %q", name)
	}
	prefix := "email.templates." + name + "."
	subjectKey, bodyKey := prefix+"subject", prefix+"body"
	subject, body := i18n.Translate(language, subjectKey), i18n.Translate(language, bodyKey)
	if subject == subjectKey || body == bodyKey {
		return nil, fmt.Errorf("missing localized email template keys for %s", name)
	}
	return []byte("Subject: " + subject + "\n---\n" + body + "\n"), nil
}

func cfgLanguage(notifier *Notifier) string {
	if notifier != nil {
		if language := i18n.Normalize(notifier.configSnapshot().Language); language != "" {
			return language
		}
	}
	return "en"
}

func localizedTemplateIssue(language, name string, err error) string {
	key := "email.errors.template_invalid"
	values := map[string]string{"name": name}
	if err == nil {
		return i18n.Format(language, "email.errors.template_named", map[string]string{"name": name, "message": i18n.Translate(language, key)})
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		key = "email.errors.template_unavailable"
	case strings.Contains(err.Error(), "unknown variable:"):
		key = "email.errors.unknown_variable"
		values["variable"] = strings.Trim(strings.TrimSpace(strings.TrimPrefix(err.Error(), "unknown variable:")), "{} \"")
	case strings.Contains(err.Error(), "invalid template syntax"):
		key = "email.errors.template_syntax"
		values["line"] = "1"
	case strings.Contains(err.Error(), "subject contains a newline"):
		key = "email.errors.subject_newline"
	case strings.Contains(err.Error(), "subject cannot be empty") || strings.Contains(err.Error(), "Subject cannot be empty"):
		key = "email.errors.subject_empty"
	case strings.Contains(err.Error(), "body cannot be empty") || strings.Contains(err.Error(), "Body cannot be empty"):
		key = "email.errors.body_empty"
	case strings.Contains(err.Error(), "unknown email template"):
		key = "email.errors.unknown_template"
	case strings.Contains(err.Error(), "invalid email template name"):
		key = "email.errors.invalid_name"
	case strings.Contains(err.Error(), "missing localized email template keys"):
		key = "email.errors.template_unavailable"
	}
	message := i18n.Format(language, key, values)
	return i18n.Format(language, "email.errors.template_named", map[string]string{"name": name, "message": message})
}

func substitute(text string, values map[string]string) string {
	return variablePattern.ReplaceAllStringFunc(text, func(match string) string { key := match[1 : len(match)-1]; return values[key] })
}

func plainTextHTML(body string) string {
	return "<!doctype html><html><body><pre style=\"white-space:pre-wrap;font-family:system-ui,sans-serif\">" + html.EscapeString(body) + "</pre></body></html>"
}

func (n *Notifier) TemplateDir() string {
	configDir := n.configSnapshot().ConfigDir
	if configDir == "" {
		return ""
	}
	return filepath.Join(configDir, "template", "email")
}

func (n *Notifier) SendTest(ctx context.Context, recipient string) error {
	message, err := n.Render("test", nil)
	if err != nil {
		return err
	}
	message.Subject = "[TEST] " + message.Subject
	message.To = recipient
	return n.Send(ctx, message)
}

func emailNow(cfg Config) time.Time {
	if cfg.Now != nil {
		return cfg.Now()
	}
	return time.Now()
}
