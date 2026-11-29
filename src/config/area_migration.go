package config

import (
	"fmt"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const serverConfigHeader = "# This node only: listen, identity, database, cache, ssl. The rest is in yaml.d/ and credentials are in secrets.yml."

type areaFile struct {
	name  string
	paths [][]string
}

type migratedDropIn struct {
	path     string
	document map[string]interface{}
}

var configAreaFiles = []areaFile{
	{name: "branding.yml", paths: [][]string{{"server", "branding"}, {"server", "seo"}, {"web", "ui"}}},
	{name: "web.yml", paths: [][]string{{"server", "cors"}, {"server", "csrf"}, {"server", "url_detection"}, {"server", "compression"}, {"server", "healthz"}, {"server", "i18n"}, {"web", "llms"}, {"web", "security"}}},
	{name: "pages.yml", paths: [][]string{{"server", "pages"}}},
	{name: "contact.yml", paths: [][]string{{"server", "contact"}}},
	{name: "privacy.yml", paths: [][]string{{"server", "privacy"}, {"server", "compliance"}, {"server", "tracking"}}},
	{name: "security.yml", paths: [][]string{{"server", "security"}, {"server", "rate_limit"}, {"server", "geoip"}, {"server", "limits"}, {"server", "tokens"}, {"data"}}},
	{name: "logs.yml", paths: [][]string{{"server", "logs"}}},
	{name: "metrics.yml", paths: [][]string{{"server", "metrics"}}},
	{name: "notifications.yml", paths: [][]string{{"server", "notifications"}}},
	{name: "tor.yml", paths: [][]string{{"server", "tor"}, {"tor"}}},
	{name: "i2p.yml", paths: [][]string{{"server", "i2p"}}},
	{name: "maintenance.yml", paths: [][]string{{"server", "maintenance"}, {"server", "scheduler"}, {"server", "update"}, {"server", "auto_update"}, {"server", "backup"}, {"server", "restore"}, {"cli"}}},
	{name: "app.yml"},
}

// migrateAreaConfig splits legacy combined configuration files into area files.
// It returns an error so Load can log one warning and continue using its merged values.
func migrateAreaConfig(configPath string) error {
	serverBytes, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read server configuration for area migration: %w", err)
	}
	serverDocument, err := decodeYAMLMap(serverBytes)
	if err != nil {
		return fmt.Errorf("parse server configuration for area migration: %w", err)
	}
	if len(serverDocument) == 0 {
		return nil
	}

	configDirectory := filepath.Dir(configPath)
	areaDirectory := filepath.Join(configDirectory, "yaml.d")
	secretsPath := filepath.Join(configDirectory, "secrets.yml")
	secretsDocument, secretsErr := readYAMLMapIfExists(secretsPath)
	if secretsErr != nil {
		return fmt.Errorf("read secrets for area migration: %w", secretsErr)
	}
	existingSecrets := cloneYAMLMap(secretsDocument)
	migrateLegacyKeys(serverDocument)
	secretCandidates := make(map[string]interface{})
	secretChanges := extractSecretValues(serverDocument, secretCandidates)
	areaDocuments := make(map[string]interface{})
	moveServerAreas(serverDocument, areaDocuments)
	moveTopLevelAreas(serverDocument, areaDocuments)

	dropIns, err := readDropInsForSecretMigration(areaDirectory, secretCandidates)
	if err != nil {
		return err
	}
	mergeSecretCandidates(secretsDocument, secretCandidates, existingSecrets)
	secretChanges = secretChanges || len(dropIns) > 0
	serverChanged := !mapsEqualAfterYAML(serverBytes, serverDocument)
	if !serverChanged && !secretChanges && len(areaDocuments) == 0 {
		return nil
	}

	if err := os.MkdirAll(areaDirectory, 0700); err != nil {
		return fmt.Errorf("create yaml.d for area migration: %w", err)
	}
	if err := os.Chmod(areaDirectory, 0700); err != nil {
		return fmt.Errorf("secure yaml.d for area migration: %w", err)
	}
	if err := atomicWriteConfig(filepath.Join(configDirectory, "server.yml.bak"), serverBytes, 0600); err != nil {
		return fmt.Errorf("back up server configuration before area migration: %w", err)
	}
	if secretChanges {
		if err := writeMergedSecrets(secretsPath, secretsDocument); err != nil {
			return fmt.Errorf("write secrets before area migration: %w", err)
		}
	}
	for _, area := range configAreaFiles {
		document, ok := asYAMLMap(areaDocuments[area.name])
		if !ok || len(document) == 0 {
			continue
		}
		path := filepath.Join(areaDirectory, area.name)
		existing, err := readYAMLMapIfExists(path)
		if err != nil {
			return fmt.Errorf("read %s before area migration: %w", path, err)
		}
		mergeYAMLMaps(existing, document)
		encoded, err := yaml.Marshal(existing)
		if err != nil {
			return fmt.Errorf("encode %s during area migration: %w", path, err)
		}
		if err := atomicWriteConfig(path, encoded, 0600); err != nil {
			return fmt.Errorf("write %s during area migration: %w", path, err)
		}
	}
	for _, dropIn := range dropIns {
		encoded, err := yaml.Marshal(dropIn.document)
		if err != nil {
			return fmt.Errorf("encode drop-in %s after secret migration: %w", dropIn.path, err)
		}
		if err := atomicWriteConfig(dropIn.path, encoded, 0600); err != nil {
			return fmt.Errorf("rewrite drop-in %s after secret migration: %w", dropIn.path, err)
		}
	}
	if serverChanged {
		encoded, err := yaml.Marshal(serverDocument)
		if err != nil {
			return fmt.Errorf("encode server.yml after area migration: %w", err)
		}
		content := serverConfigHeader + "\n\n" + string(encoded)
		if err := atomicWriteConfig(configPath, []byte(content), 0600); err != nil {
			return fmt.Errorf("rewrite server.yml after area migration: %w", err)
		}
	}
	return nil
}

func migrateLegacyKeys(document map[string]interface{}) {
	for _, pair := range []struct {
		oldPath []string
		newPath []string
	}{
		{[]string{"server", "logging"}, []string{"server", "logs"}},
		{[]string{"server", "schedule"}, []string{"server", "scheduler"}},
		{[]string{"server", "web"}, []string{"web"}},
	} {
		old, exists := removeYAMLPath(document, pair.oldPath)
		if !exists {
			continue
		}
		current, exists := getYAMLPath(document, pair.newPath)
		if !exists {
			setYAMLPath(document, pair.newPath, old)
			continue
		}
		oldMap, oldIsMap := asYAMLMap(old)
		currentMap, currentIsMap := asYAMLMap(current)
		if oldIsMap && currentIsMap {
			mergeYAMLMaps(currentMap, oldMap)
		}
	}
	moveLegacyValue(document, []string{"server", "logs", "access_format"}, []string{"server", "logs", "access", "format"}, false)
	moveLegacyValue(document, []string{"web", "cookie_consent", "message"}, []string{"server", "privacy", "consent", "message"}, false)
	moveLegacyValue(document, []string{"web", "cookie_consent", "policy_url"}, []string{"server", "privacy", "consent", "policy", "url"}, false)
	removeLegacyPaths(document, []string{"web", "cookie_consent", "enabled"})
	moveLegacyValue(document, []string{"server", "security_headers", "hsts"}, []string{"web", "hsts", "enabled"}, false)
	moveLegacyValue(document, []string{"server", "security_headers", "hsts_max_age"}, []string{"web", "hsts", "max_age_seconds"}, false)
	removeLegacyPaths(document, []string{"server", "security_headers"})
	moveLegacySection(document, []string{"server", "security", "hsts"}, []string{"web", "hsts"})
	moveLegacySection(document, []string{"server", "security", "nel"}, []string{"web", "headers", "nel"})
	moveLegacySection(document, []string{"server", "security", "headers", "clear_site_data"}, []string{"web", "headers", "clear_site_data"})
	removeLegacyPaths(document, []string{"server", "security", "headers"})
	moveLegacySection(document, []string{"server", "security", "csrf"}, []string{"server", "csrf"})
	moveLegacySection(document, []string{"web", "csrf"}, []string{"server", "csrf"})
	if database, ok := asYAMLMap(getYAMLPathValue(document, []string{"database"})); ok {
		if value, exists := database["type"]; exists {
			if _, hasDriver := database["driver"]; !hasDriver {
				database["driver"] = value
			}
			delete(database, "type")
		}
		if primary, ok := asYAMLMap(database["primary"]); ok {
			delete(database, "primary")
			mergeYAMLMaps(database, primary)
		}
	}
	moveLegacySection(document, []string{"database"}, []string{"server", "database"})
	moveLegacyValue(document, []string{"server", "title"}, []string{"server", "branding", "title"}, false)
	moveLegacyValue(document, []string{"server", "description"}, []string{"server", "branding", "description"}, false)
	moveLegacyValue(document, []string{"server", "seo", "default_title"}, []string{"server", "branding", "title"}, true)
	moveLegacyValue(document, []string{"server", "seo", "default_description"}, []string{"server", "branding", "description"}, true)
	moveLegacyValue(document, []string{"server", "seo", "opengraph", "image"}, []string{"server", "seo", "og_image"}, true)
	removeLegacyPaths(document, []string{"server", "seo", "opengraph", "description"}, []string{"server", "seo", "enabled"}, []string{"server", "seo", "sitemap", "enabled"}, []string{"server", "seo", "feed", "enabled"})
	moveLegacyValue(document, []string{"server", "seo", "twitter", "site"}, []string{"server", "seo", "twitter_handle"}, true)
	moveLegacyValue(document, []string{"server", "branding", "logo_url"}, []string{"server", "branding", "logo"}, false)
	moveLegacyValue(document, []string{"server", "branding", "favicon_url"}, []string{"server", "branding", "favicon"}, false)
	moveLegacyValue(document, []string{"server", "branding", "primary_color"}, []string{"web", "ui", "accent"}, false)
	if value, exists := removeYAMLPath(document, []string{"server", "branding", "footer_text"}); exists {
		if _, has := getYAMLPath(document, []string{"server", "branding", "content", "footer"}); !has {
			setYAMLPath(document, []string{"server", "branding", "content", "footer"}, map[string]interface{}{"format": "html", "body": "<p>" + html.EscapeString(fmt.Sprint(value)) + "</p>"})
		}
	}
	removeLegacyPaths(document, []string{"server", "branding", "theme_color"}, []string{"server", "branding", "source_code_url"})
	moveLegacyValue(document, []string{"web", "favicon_url"}, []string{"server", "branding", "favicon"}, false)
	moveLegacyValue(document, []string{"web", "ui", "favicon"}, []string{"server", "branding", "favicon"}, false)
	moveLegacyValue(document, []string{"web", "ui", "logo"}, []string{"server", "branding", "logo"}, false)
	if value, exists := removeYAMLPath(document, []string{"web", "footer", "custom_html"}); exists {
		if _, has := getYAMLPath(document, []string{"server", "branding", "content", "footer"}); !has {
			setYAMLPath(document, []string{"server", "branding", "content", "footer"}, map[string]interface{}{"format": "html", "body": value})
		}
	}
	for _, page := range []string{"about", "privacy", "terms"} {
		if body, exists := removeYAMLPath(document, []string{"server", "pages", page, "content"}); exists {
			target := []string{"server", "branding", "content", page}
			if _, has := getYAMLPath(document, target); !has {
				setYAMLPath(document, target, map[string]interface{}{"format": "md", "body": body})
			}
		}
	}
	moveLegacyValue(document, []string{"server", "admin", "email"}, []string{"server", "contact", "admin", "email"}, false)
	removeLegacyPaths(document, []string{"server", "admin", "path"}, []string{"server", "admin", "password"}, []string{"server", "admin", "token"}, []string{"server", "admin", "username"}, []string{"server", "admin", "two_factor"})
	migrateHTTPSPort(document)
	moveLegacyValue(document, []string{"server", "ssl", "dns01", "provider"}, []string{"server", "ssl", "letsencrypt", "dns_provider"}, false)
	moveLegacyValue(document, []string{"server", "ssl", "dns01", "credentials"}, []string{"server", "ssl", "letsencrypt", "dns_credentials"}, false)
	moveLegacyValue(document, []string{"server", "ssl", "letsencrypt", "provider"}, []string{"server", "ssl", "letsencrypt", "dns_provider"}, false)
	moveLegacyValue(document, []string{"server", "ssl", "letsencrypt", "credentials_encrypted"}, []string{"server", "ssl", "letsencrypt", "dns_credentials"}, false)
	removeLegacyPaths(document, []string{"server", "ssl", "dns01"}, []string{"server", "ssl", "letsencrypt", "validated_at"}, []string{"server", "ssl", "letsencrypt", "domain"}, []string{"server", "ssl", "letsencrypt", "domains"})
	removeLegacyPaths(document,
		[]string{"web", "llms", "enabled"}, []string{"server", "privacy", "content"}, []string{"server", "mcp"},
		[]string{"server", "rate_limit", "enabled"}, []string{"server", "rate_limit", "requests"}, []string{"server", "rate_limit", "window"}, []string{"server", "scheduler", "enabled"}, []string{"server", "maintenance_mode"},
		[]string{"server", "i18n", "auto_detect"}, []string{"server", "i18n", "rtl_languages"}, []string{"server", "i18n", "show_selector"}, []string{"server", "i18n", "translations_dir"},
		[]string{"server", "geoip", "dir"}, []string{"server", "geoip", "databases"}, []string{"server", "geoip", "country_mode"}, []string{"server", "database", "sqlite"}, []string{"server", "metrics", "endpoint"},
		[]string{"server", "notifications", "email_enabled"}, []string{"server", "notifications", "webhook_enabled"}, []string{"server", "secret_key"}, []string{"web", "permissions_policy"}, []string{"web", "honor_dnt"}, []string{"web", "robots", "ai_bots"})
	migrateSchedulerTasks(document)
}

func moveLegacyValue(document map[string]interface{}, oldPath, newPath []string, onlyIfEmpty bool) {
	value, exists := removeYAMLPath(document, oldPath)
	if !exists {
		return
	}
	current, present := getYAMLPath(document, newPath)
	if present && (!onlyIfEmpty || !legacyValueEmpty(current)) {
		return
	}
	setYAMLPath(document, newPath, value)
}

func moveLegacySection(document map[string]interface{}, oldPath, newPath []string) {
	old, exists := removeYAMLPath(document, oldPath)
	if !exists {
		return
	}
	current, present := getYAMLPath(document, newPath)
	if !present {
		setYAMLPath(document, newPath, old)
		return
	}
	oldMap, oldOK := asYAMLMap(old)
	currentMap, currentOK := asYAMLMap(current)
	if oldOK && currentOK {
		mergeYAMLMaps(currentMap, oldMap)
	}
}

func removeLegacyPaths(document map[string]interface{}, paths ...[]string) {
	for _, path := range paths {
		removeYAMLPath(document, path)
	}
}

func legacyValueEmpty(value interface{}) bool {
	return value == nil || strings.TrimSpace(fmt.Sprint(value)) == ""
}

func migrateHTTPSPort(document map[string]interface{}) {
	https, exists := removeYAMLPath(document, []string{"server", "https_port"})
	if !exists || legacyValueEmpty(https) {
		return
	}
	port, ok := getYAMLPath(document, []string{"server", "port"})
	if !ok {
		return
	}
	portText := strings.TrimSpace(fmt.Sprint(port))
	if strings.Contains(portText, ",") {
		return
	}
	httpsNumber, err := strconv.Atoi(strings.TrimSpace(fmt.Sprint(https)))
	if err != nil || httpsNumber <= 0 {
		return
	}
	if _, err := strconv.Atoi(portText); err != nil {
		return
	}
	setYAMLPath(document, []string{"server", "port"}, portText+","+strconv.Itoa(httpsNumber))
}

func migrateSchedulerTasks(document map[string]interface{}) {
	tasks, ok := asYAMLMap(getYAMLPathValue(document, []string{"server", "scheduler", "tasks"}))
	if !ok {
		return
	}
	allowed := map[string]bool{"enabled": true, "schedule": true, "retry_on_fail": true, "retry_delay": true}
	defaults := defaultSchedulerConfig().Tasks
	for name, raw := range tasks {
		task, ok := asYAMLMap(raw)
		if !ok {
			delete(tasks, name)
			continue
		}
		for key := range task {
			if !allowed[key] {
				delete(task, key)
			}
		}
		if len(task) == 0 {
			delete(tasks, name)
			continue
		}
		if defaultTask, known := defaults[name]; known {
			encoded, err := yaml.Marshal(task)
			var parsed SchedulerTaskConfig
			if err == nil && yaml.Unmarshal(encoded, &parsed) == nil && reflect.DeepEqual(parsed, defaultTask) {
				delete(tasks, name)
			}
		}
	}
}

func moveServerAreas(serverDocument, destinations map[string]interface{}) {
	server, ok := asYAMLMap(serverDocument["server"])
	if !ok {
		return
	}
	for _, area := range configAreaFiles {
		for _, path := range area.paths {
			if len(path) < 2 || path[0] != "server" {
				continue
			}
			if value, exists := removeYAMLPath(serverDocument, path); exists {
				areaDocument := destinations[area.name]
				if areaDocument == nil {
					areaDocument = make(map[string]interface{})
					destinations[area.name] = areaDocument
				}
				setYAMLPath(areaDocument.(map[string]interface{}), path, value)
			}
		}
	}
	if len(server) == 0 {
		delete(serverDocument, "server")
	}
}

func moveTopLevelAreas(serverDocument, destinations map[string]interface{}) {
	for _, area := range configAreaFiles {
		for _, path := range area.paths {
			if len(path) != 1 {
				continue
			}
			if value, exists := removeYAMLPath(serverDocument, path); exists {
				areaDocument := destinations[area.name]
				if areaDocument == nil {
					areaDocument = make(map[string]interface{})
					destinations[area.name] = areaDocument
				}
				setYAMLPath(areaDocument.(map[string]interface{}), path, value)
			}
		}
	}
	app, _ := asYAMLMap(destinations["app.yml"])
	for key, value := range serverDocument {
		if key == "server" || key == "web" {
			continue
		}
		if app == nil {
			app = make(map[string]interface{})
			destinations["app.yml"] = app
		}
		app[key] = value
		delete(serverDocument, key)
	}
	web, ok := asYAMLMap(serverDocument["web"])
	if ok {
		if ui, exists := web["ui"]; exists {
			branding := destinations["branding.yml"]
			if branding == nil {
				branding = make(map[string]interface{})
				destinations["branding.yml"] = branding
			}
			setYAMLPath(branding.(map[string]interface{}), []string{"web", "ui"}, ui)
			delete(web, "ui")
		}
		if len(web) > 0 {
			area := destinations["web.yml"]
			if area == nil {
				area = make(map[string]interface{})
				destinations["web.yml"] = area
			}
			setYAMLPath(area.(map[string]interface{}), []string{"web"}, web)
		}
		delete(serverDocument, "web")
	}
}

func readDropInsForSecretMigration(directory string, secrets map[string]interface{}) ([]migratedDropIn, error) {
	info, err := os.Lstat(directory)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect yaml.d for secret migration: %w", err)
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, nil
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, fmt.Errorf("list yaml.d for secret migration: %w", err)
	}
	changed := make([]migratedDropIn, 0)
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || (filepath.Ext(name) != ".yml" && filepath.Ext(name) != ".yaml") {
			continue
		}
		path := filepath.Join(directory, name)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			continue
		}
		relative, err := filepath.Rel(directory, resolved)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			continue
		}
		fileInfo, err := os.Stat(resolved)
		if err != nil || !fileInfo.Mode().IsRegular() {
			continue
		}
		content, err := os.ReadFile(resolved)
		if err != nil {
			return nil, fmt.Errorf("read drop-in %s for secret migration: %w", resolved, err)
		}
		document, err := decodeYAMLMap(content)
		if err != nil {
			continue
		}
		if extractSecretValues(document, secrets) {
			changed = append(changed, migratedDropIn{path: resolved, document: document})
		}
	}
	return changed, nil
}

func extractSecretValues(document, secrets map[string]interface{}) bool {
	changed := false
	paths := [][]string{
		{"server", "token"},
		{"server", "security", "encryption_key"},
		{"server", "security", "encryption_key_version"},
		{"server", "security", "installation_secret"},
		{"server", "security", "installation_secret_previous"},
		{"server", "security", "installation_secret_previous_expires"},
		{"server", "security", "encryption_key_previous"},
		{"server", "security", "encryption_key_previous_expires"},
		{"server", "notifications", "email", "smtp", "password"},
		{"server", "cache", "password"},
		{"server", "database", "token"},
		{"server", "pages", "contact", "captcha_secret_key"},
		{"server", "ssl", "letsencrypt", "dns_credentials"},
		{"data", "cve", "api_key"},
		{"server", "backup", "encryption_password"},
		{"server", "metrics", "auth", "tokens"},
	}
	for _, path := range paths {
		if value, exists := removeYAMLPath(document, path); exists {
			setYAMLPathOverride(secrets, path, value)
			changed = true
		}
	}
	for _, path := range [][]string{{"server", "database", "url"}, {"server", "cache", "url"}} {
		if value, exists := getYAMLPath(document, path); exists && isCredentialURL(value) {
			value, _ = removeYAMLPath(document, path)
			setYAMLPathOverride(secrets, path, value)
			changed = true
		}
	}
	contact, _ := asYAMLMap(getYAMLPathValue(document, []string{"server", "contact"}))
	for role, roleValue := range contact {
		if role == "" {
			continue
		}
		roleMap, ok := asYAMLMap(roleValue)
		if !ok {
			continue
		}
		_, exists := roleMap["webhooks"]
		if !exists {
			continue
		}
		value, _ := removeYAMLPath(document, []string{"server", "contact", role, "webhooks"})
		setYAMLPathOverride(secrets, []string{"server", "contact", role, "webhooks"}, value)
		changed = true
	}
	return changed
}

func setYAMLPathOverride(document map[string]interface{}, path []string, value interface{}) {
	if len(path) == 0 {
		return
	}
	current := document
	for _, key := range path[:len(path)-1] {
		next, ok := asYAMLMap(current[key])
		if !ok {
			next = make(map[string]interface{})
			current[key] = next
		}
		current = next
	}
	key := path[len(path)-1]
	if currentMap, ok := asYAMLMap(current[key]); ok {
		if incomingMap, ok := asYAMLMap(value); ok {
			mergeYAMLOverride(currentMap, incomingMap)
			return
		}
	}
	current[key] = value
}

func mergeYAMLOverride(destination, source map[string]interface{}) {
	for key, sourceValue := range source {
		if destinationValue, exists := destination[key]; exists {
			destinationMap, destinationNested := asYAMLMap(destinationValue)
			sourceMap, sourceNested := asYAMLMap(sourceValue)
			if destinationNested && sourceNested {
				mergeYAMLOverride(destinationMap, sourceMap)
				continue
			}
		}
		destination[key] = sourceValue
	}
}

func cloneYAMLMap(source map[string]interface{}) map[string]interface{} {
	cloned := make(map[string]interface{}, len(source))
	for key, value := range source {
		if nested, ok := asYAMLMap(value); ok {
			cloned[key] = cloneYAMLMap(nested)
		} else {
			cloned[key] = value
		}
	}
	return cloned
}

func mergeSecretCandidates(destination, candidates, existing map[string]interface{}) {
	for key, candidate := range candidates {
		current, isConfigured := existing[key]
		value, isNested := asYAMLMap(candidate)
		if isConfigured {
			configured, configuredNested := asYAMLMap(current)
			if isNested && configuredNested {
				destinationMap, ok := asYAMLMap(destination[key])
				if !ok {
					destinationMap = make(map[string]interface{})
					destination[key] = destinationMap
				}
				mergeSecretCandidates(destinationMap, value, configured)
			}
			continue
		}
		destination[key] = candidate
	}
}

func isCredentialURL(value interface{}) bool {
	text, ok := value.(string)
	if !ok {
		return false
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return false
	}
	if parsed.User != nil {
		return true
	}
	for key := range parsed.Query() {
		switch strings.ToLower(key) {
		case "password", "pwd", "token", "authtoken", "auth":
			return true
		}
	}
	return false
}

func writeMergedSecrets(path string, document map[string]interface{}) error {
	encoded, err := yaml.Marshal(document)
	if err != nil {
		return err
	}
	return atomicWriteConfig(path, encoded, 0600)
}

func readYAMLMapIfExists(path string) (map[string]interface{}, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return make(map[string]interface{}), nil
	}
	if err != nil {
		return nil, err
	}
	return decodeYAMLMap(content)
}

func decodeYAMLMap(content []byte) (map[string]interface{}, error) {
	var document map[string]interface{}
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, err
	}
	if document == nil {
		document = make(map[string]interface{})
	}
	return document, nil
}

func asYAMLMap(value interface{}) (map[string]interface{}, bool) {
	if value == nil {
		return nil, false
	}
	if result, ok := value.(map[string]interface{}); ok {
		return result, true
	}
	if result, ok := value.(map[interface{}]interface{}); ok {
		converted := make(map[string]interface{}, len(result))
		for key, item := range result {
			text, ok := key.(string)
			if !ok {
				return nil, false
			}
			converted[text] = item
		}
		return converted, true
	}
	return nil, false
}

func getYAMLPathValue(document map[string]interface{}, path []string) interface{} {
	value, _ := getYAMLPath(document, path)
	return value
}

func getYAMLPath(document map[string]interface{}, path []string) (interface{}, bool) {
	current := document
	for index, key := range path {
		value, exists := current[key]
		if !exists {
			return nil, false
		}
		if index == len(path)-1 {
			return value, true
		}
		next, ok := asYAMLMap(value)
		if !ok {
			return nil, false
		}
		current = next
	}
	return nil, false
}

func removeYAMLPath(document map[string]interface{}, path []string) (interface{}, bool) {
	if len(path) == 0 {
		return nil, false
	}
	current := document
	for _, key := range path[:len(path)-1] {
		next, ok := asYAMLMap(current[key])
		if !ok {
			return nil, false
		}
		current = next
	}
	key := path[len(path)-1]
	value, exists := current[key]
	if exists {
		delete(current, key)
	}
	return value, exists
}

func setYAMLPath(document map[string]interface{}, path []string, value interface{}) {
	if len(path) == 0 {
		return
	}
	current := document
	for _, key := range path[:len(path)-1] {
		next, ok := asYAMLMap(current[key])
		if !ok {
			next = make(map[string]interface{})
			current[key] = next
		}
		current = next
	}
	current[path[len(path)-1]] = value
}

func mergeYAMLMaps(destination, source map[string]interface{}) {
	for key, sourceValue := range source {
		destinationValue, exists := destination[key]
		if !exists {
			destination[key] = sourceValue
			continue
		}
		destinationMap, destinationIsMap := asYAMLMap(destinationValue)
		sourceMap, sourceIsMap := asYAMLMap(sourceValue)
		if destinationIsMap && sourceIsMap {
			mergeYAMLMaps(destinationMap, sourceMap)
		}
	}
}

func mapsEqualAfterYAML(original []byte, updated map[string]interface{}) bool {
	oldMap, err := decodeYAMLMap(original)
	if err != nil {
		return false
	}
	oldBytes, err := yaml.Marshal(oldMap)
	if err != nil {
		return false
	}
	updatedBytes, err := yaml.Marshal(updated)
	return err == nil && string(oldBytes) == string(updatedBytes)
}

func atomicWriteConfig(path string, content []byte, permission os.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".area-migration-*.tmp")
	if err != nil {
		return err
	}
	temporaryPath := temporary.Name()
	defer func() { _ = os.Remove(temporaryPath) }()
	if err := temporary.Chmod(permission); err != nil {
		_ = temporary.Close()
		return err
	}
	if _, err := temporary.Write(content); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return err
	}
	if err := temporary.Close(); err != nil {
		return err
	}
	if err := os.Rename(temporaryPath, path); err != nil {
		return err
	}
	return syncDirectory(directory)
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	defer func() { _ = handle.Close() }()
	return handle.Sync()
}
