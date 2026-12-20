package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"gopkg.in/yaml.v3"
)

var legacyMigrationFailed atomic.Bool

// LegacyMigrationFailed reports whether a legacy key could not be migrated
// safely during the current configuration load.
func LegacyMigrationFailed() bool { return legacyMigrationFailed.Load() }

// migrateAreaConfig applies legacy-key migration in place, then migrates the
// legacy drop-in directory without splitting configuration files into areas.
func migrateAreaConfig(configPath string) error {
	legacyMigrationFailed.Store(false)
	configDirectory := filepath.Dir(configPath)
	oldDirectory := filepath.Join(configDirectory, "yaml.d")
	newDirectory := filepath.Join(configDirectory, "server.d")
	if _, err := os.Lstat(newDirectory); err == nil {
		if _, oldErr := os.Lstat(oldDirectory); oldErr == nil {
			log.Printf("WARN ignoring legacy configuration directory %s because %s exists", oldDirectory, newDirectory)
		}
	} else if !os.IsNotExist(err) {
		return err
	} else if _, err := os.Lstat(oldDirectory); err == nil {
		if err := os.Rename(oldDirectory, newDirectory); err != nil {
			log.Printf("WARN configuration directory is read-only; reading legacy %s as server.d: %v", oldDirectory, err)
		} else {
			log.Printf("INFO migrated legacy configuration directory %s to %s", oldDirectory, newDirectory)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	dropDirectory := newDirectory
	if _, err := os.Lstat(dropDirectory); os.IsNotExist(err) {
		dropDirectory = oldDirectory
	}
	files := []string{configPath}
	entries, err := os.ReadDir(dropDirectory)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") || (filepath.Ext(entry.Name()) != ".yml" && filepath.Ext(entry.Name()) != ".yaml") {
			continue
		}
		files = append(files, filepath.Join(dropDirectory, entry.Name()))
	}
	for _, filename := range files {
		if err := migrateLegacyConfigFile(filename); err != nil {
			log.Printf("WARN could not migrate legacy configuration in %s: %v", filename, err)
		}
	}
	return nil
}

func migrateLegacyConfigFile(filename string) error {
	content, err := os.ReadFile(filename)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	updated, changed, err := normalizeLegacyConfigYAML(content, filepath.Dir(filename))
	if err != nil {
		legacyMigrationFailed.Store(true)
		return err
	}
	if !changed {
		return nil
	}
	info, err := os.Lstat(filename)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("configuration source is not a regular file")
	}
	if err := atomicWriteConfig(filename+".bak", content, 0600); err != nil {
		legacyMigrationFailed.Store(true)
		return err
	}
	if bytes.Equal(content, updated) {
		return nil
	}
	if err := atomicWriteConfig(filename, updated, 0600); err != nil {
		legacyMigrationFailed.Store(true)
		return err
	}
	return nil
}

// normalizeLegacyConfigYAML returns an in-memory canonical form for read-only
// configuration mounts. Callers may decode it without writing the file.
func normalizeLegacyConfigYAML(content []byte, configDirectory string) ([]byte, bool, error) {
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return content, false, nil
	}
	if len(document.Content) == 0 || document.Content[0].Kind != yaml.MappingNode {
		return content, false, nil
	}
	changed := migrateLegacyNode(document.Content[0], configDirectory)
	if !changed {
		return content, false, nil
	}
	updated, err := yaml.Marshal(&document)
	if err != nil {
		return nil, false, err
	}
	return updated, true, nil
}

func migrateLegacyNode(root *yaml.Node, configDirectory string) bool {
	changed := false
	server := yamlNodeMapValue(root, "server")
	if server != nil {
		identity := map[string]bool{"port": true, "fqdn": true, "address": true, "mode": true, "baseurl": true, "api_version": true, "daemonize": true, "token": true, "pid": true}
		names := make([]string, 0, len(server.Content)/2)
		for index := 0; index+1 < len(server.Content); index += 2 {
			if !identity[server.Content[index].Value] {
				names = append(names, server.Content[index].Value)
			}
		}
		for _, name := range names {
			server = yamlNodeMapValue(root, "server")
			if server == nil {
				break
			}
			value := yamlNodeMapValue(server, name)
			if value == nil {
				continue
			}
			if identity[name] {
				continue
			}
			var target []string
			switch name {
			case "pidfile":
				target = []string{"server", "pid"}
			case "cors":
				target = []string{"web", "cors"}
			case "csrf":
				target = []string{"web", "csrf"}
			case "https_port":
				migrateHTTPSPort(root, value)
				removeYAMLNodePath(server, []string{name})
				changed = true
				continue
			case "schedule":
				if migrateLegacySchedule(root, value) {
					removeYAMLNodePath(server, []string{name})
					changed = true
				}
				continue
			case "maintenance_mode", "secret_key":
				removeYAMLNodePath(server, []string{name})
				changed = true
				continue
			case "email":
				if migrateLegacyEmail(root, value) {
					removeYAMLNodePath(server, []string{name})
					changed = true
				}
				continue
			case "title", "description":
				target = []string{"branding", name}
			default:
				section := name
				switch name {
				case "logs", "logging":
					section = "log"
					migrateLogNode(value)
				case "database":
					section = "db"
				case "ssl":
					migrateSSLNode(root, value, configDirectory)
					if legacyMigrationFailed.Load() {
						continue
					}
				case "rate_limit", "limits":
					section = "limit"
				case "notifications":
					section = "notify"
					migrateNotificationNode(value)
				case "users":
					section = "user"
				case "orgs":
					section = "org"
				case "pages":
					section = "page"
					migratePagesNode(root, value)
				case "tokens":
					section = "token"
				case "trusted_proxies":
					section = "proxy"
				case "branding":
					migrateBrandingNode(root, value)
				case "privacy":
					migratePrivacyNode(root, value)
				case "security":
					migrateSecurityNode(root, value)
				case "security_headers":
					migrateSecurityHeadersNode(root, value)
					removeYAMLNodePath(server, []string{name})
					changed = true
					continue
				case "seo":
					migrateSEONode(root, value)
				case "admin":
					migrateAdminNode(root, value)
					removeYAMLNodePath(server, []string{name})
					changed = true
					continue
				}
				target = []string{section}
			}
			moveYAMLNode(root, []string{"server", name}, target)
			changed = true
		}
	}
	changed = migrateLegacyTopLevel(root, configDirectory) || changed
	return changed
}

func migrateLegacyTopLevel(root *yaml.Node, configDirectory string) bool {
	changed := false
	if db := yamlNodeMapValue(root, "db"); db != nil {
		if moveYAMLNode(db, []string{"type"}, []string{"driver"}) {
			changed = true
		}
		if primary := yamlNodeMapValue(db, "primary"); primary != nil {
			mergeYAMLNodeMap(db, primary)
			removeYAMLNodePath(db, []string{"primary"})
			changed = true
		}
	}
	if ssl := yamlNodeMapValue(root, "ssl"); ssl != nil {
		changed = migrateSSLNode(root, ssl, configDirectory) || changed
	}
	if metrics := yamlNodeMapValue(root, "metrics"); metrics != nil {
		if auth := yamlNodeMapValue(metrics, "auth"); auth != nil {
			if tokens := yamlNodeMapValue(auth, "tokens"); tokens != nil {
				for index := 0; index+1 < len(tokens.Content); index += 2 {
					name := tokens.Content[index].Value
					path := []string{"metrics", name, "token"}
					if name == "loki" {
						path = []string{"metrics", "loki", "token", "pull"}
					}
					setNodePathIfMissing(root, path, tokens.Content[index+1])
					changed = true
				}
				removeYAMLNodePath(auth, []string{"tokens"})
			}
			if len(auth.Content) == 0 {
				removeYAMLNodePath(metrics, []string{"auth"})
			}
		}
		if value := yamlNodeMapValue(metrics, "loki"); value != nil {
			if moveYAMLNode(value, []string{"push_url"}, []string{"url"}) {
				changed = true
			}
			if moveYAMLNode(value, []string{"tenant_id"}, []string{"tenant"}) {
				changed = true
			}
			if moveYAMLNode(value, []string{"auth_bearer_token"}, []string{"token", "push"}) {
				changed = true
			}
			if moveYAMLNode(value, []string{"token"}, []string{"token", "push"}) {
				changed = true
			}
		}
	}
	if oldLogs := yamlNodeMapValue(root, "logs"); oldLogs != nil {
		if loki := yamlNodeMapValue(oldLogs, "loki"); loki != nil {
			moveYAMLNode(loki, []string{"push_url"}, []string{"url"})
			moveYAMLNode(loki, []string{"tenant_id"}, []string{"tenant"})
			moveYAMLNode(loki, []string{"auth_bearer_token"}, []string{"token", "push"})
			moveYAMLNode(root, []string{"logs", "loki"}, []string{"metrics", "loki"})
			changed = true
		}
	}
	if scheduler := yamlNodeMapValue(root, "scheduler"); scheduler != nil {
		if rotation := yamlNodeMapValue(scheduler, "log_rotation"); rotation != nil {
			if compress := yamlNodeMapValue(rotation, "compress"); compress != nil {
				if yamlNodeAtPath(root, []string{"log", "compress"}) == nil && yamlNodeAtPath(root, []string{"log", "audit", "compress"}) == nil {
					setNodePathIfMissing(root, []string{"log", "compress"}, compress)
				}
				removeYAMLNodePath(rotation, []string{"compress"})
				changed = true
			}
		}
	}
	if web := yamlNodeMapValue(root, "web"); web != nil {
		if old := yamlNodeMapValue(web, "favicon_url"); old != nil {
			setNodePathIfMissing(root, []string{"branding", "favicon"}, old)
			removeYAMLNodePath(web, []string{"favicon_url"})
			changed = true
		}
		if ui := yamlNodeMapValue(web, "ui"); ui != nil {
			if old := yamlNodeMapValue(ui, "favicon"); old != nil {
				setNodePathIfMissing(root, []string{"branding", "favicon"}, old)
				removeYAMLNodePath(ui, []string{"favicon"})
				changed = true
			}
			if old := yamlNodeMapValue(ui, "logo"); old != nil {
				setNodePathIfMissing(root, []string{"branding", "logo"}, old)
				removeYAMLNodePath(ui, []string{"logo"})
				changed = true
			}
		}
		if footer := yamlNodeMapValue(web, "footer"); footer != nil {
			if old := yamlNodeMapValue(footer, "custom_html"); old != nil {
				setFooterContent(root, old)
				removeYAMLNodePath(footer, []string{"custom_html"})
				changed = true
			}
		}
	}
	for _, mapping := range []struct{ from, to []string }{
		{[]string{"web", "cookie_consent", "message"}, []string{"privacy", "consent", "message"}},
		{[]string{"web", "cookie_consent", "policy_url"}, []string{"privacy", "consent", "policy", "url"}},
		{[]string{"server", "security", "headers", "clear_site_data"}, []string{"web", "headers", "clear_site_data"}},
	} {
		if moveYAMLNode(root, mapping.from, mapping.to) {
			changed = true
		}
	}
	if web := yamlNodeMapValue(root, "web"); web != nil {
		removeYAMLNodePath(web, []string{"cookie_consent", "enabled"})
		if hsts := yamlNodeMapValue(web, "hsts"); hsts != nil {
			if moveYAMLNode(hsts, []string{"max_age"}, []string{"max_age_seconds"}) {
				changed = true
			}
		}
	}
	changed = removeLegacyPaths(root, [][]string{
		{"web", "cookie_consent", "enabled"}, {"web", "permissions_policy"}, {"web", "honor_dnt"}, {"web", "robots", "ai_bots"},
		{"web", "llms", "enabled"}, {"mcp"}, {"metrics", "endpoint"}, {"notify", "email_enabled"}, {"notify", "webhook_enabled"},
		{"scheduler", "enabled"}, {"i18n", "auto_detect"}, {"i18n", "rtl_languages"}, {"i18n", "show_selector"}, {"i18n", "translations_dir"},
		{"geoip", "enabled"}, {"geoip", "dir"}, {"geoip", "databases"}, {"geoip", "country_mode"}, {"db", "sqlite"}, {"db", "cache", "enabled"}, {"db", "cache", "offline_mode"},
		{"limit", "enabled"}, {"limit", "requests"}, {"limit", "window"}, {"limit", "auth"}, {"limits", "auth"},
	}) || changed
	changed = normalizeConfigTail(root, nil) || changed
	return changed
}

func migrateSSLNode(root, node *yaml.Node, configDirectory string) bool {
	changed := false
	letsencrypt := yamlNodeMapValue(node, "letsencrypt")
	dns01 := yamlNodeMapValue(node, "dns01")
	if letsencrypt == nil && dns01 != nil {
		letsencrypt = ensureNodeMapPath(node, []string{"letsencrypt"})
		changed = true
	}
	if letsencrypt == nil {
		return changed
	}
	if !migrateEncryptedDNSCredentials(root, letsencrypt, configDirectory) {
		return changed
	}
	letsencryptProvider := yamlNodeMapValue(letsencrypt, "provider")
	dnsProvider := yamlNodeMapValue(dns01, "provider")
	canonical := yamlNodeMapValue(letsencrypt, "dns_provider")
	if canonical == nil && letsencryptProvider != nil && dnsProvider != nil && letsencryptProvider.Value != dnsProvider.Value {
		log.Printf("ERROR conflicting legacy Let's Encrypt DNS provider aliases; configuration migration skipped")
		legacyMigrationFailed.Store(true)
		return changed
	}
	if canonical == nil {
		if letsencryptProvider != nil {
			setNodePathIfMissing(letsencrypt, []string{"dns_provider"}, letsencryptProvider)
			changed = true
		} else if dnsProvider != nil {
			setNodePathIfMissing(letsencrypt, []string{"dns_provider"}, dnsProvider)
			changed = true
		}
	}
	changed = removeYAMLNodePath(letsencrypt, []string{"provider"}) || changed
	if dns01 != nil && yamlNodeAtPath(dns01, []string{"credentials_encrypted"}) == nil {
		changed = removeYAMLNodePath(node, []string{"dns01"}) || changed
	} else if dns01 != nil {
		changed = removeYAMLNodePath(dns01, []string{"provider"}) || changed
	}
	letsencrypt = yamlNodeMapValue(node, "letsencrypt")
	if letsencrypt != nil {
		credentials := yamlNodeMapValue(letsencrypt, "dns_credentials")
		if credentials == nil {
			credentials = ensureNodeMapPath(letsencrypt, []string{"dns_credentials"})
		}
		for index := len(letsencrypt.Content) - 2; index >= 0; index -= 2 {
			key := letsencrypt.Content[index].Value
			if !strings.HasPrefix(key, "dns_credentials_") {
				continue
			}
			name := strings.TrimPrefix(key, "dns_credentials_")
			if yamlNodeMapValue(credentials, name) != nil {
				log.Printf("WARN canonical DNS credential %s overrides legacy flat key", name)
			} else {
				setNodePathIfMissing(credentials, []string{name}, letsencrypt.Content[index+1])
			}
			removeYAMLNodePath(letsencrypt, []string{key})
			changed = true
		}
	}
	return changed
}

func migrateEncryptedDNSCredentials(root, letsencrypt *yaml.Node, configDirectory string) bool {
	legacy := yamlNodeMapValue(letsencrypt, "credentials_encrypted")
	dns01 := yamlNodeAtPath(root, []string{"server", "ssl", "dns01", "credentials_encrypted"})
	if legacy == nil && dns01 == nil {
		return true
	}
	provider := yamlNodeMapValue(letsencrypt, "dns_provider")
	if provider == nil {
		provider = yamlNodeMapValue(letsencrypt, "provider")
	}
	if provider == nil {
		provider = yamlNodeAtPath(root, []string{"server", "ssl", "dns01", "provider"})
	}
	if provider == nil || strings.TrimSpace(provider.Value) == "" {
		legacyMigrationFailed.Store(true)
		log.Printf("ERROR legacy encrypted DNS credentials cannot migrate without a DNS provider")
		return false
	}
	key, err := ReadEncryptionKey(filepath.Join(configDirectory, "secrets.yml"))
	if err != nil {
		legacyMigrationFailed.Store(true)
		log.Printf("ERROR legacy encrypted DNS credentials could not be decrypted")
		return false
	}
	credentials := yamlNodeMapValue(letsencrypt, "dns_credentials")
	pending := map[string]string{}
	for _, source := range []*yaml.Node{legacy, dns01} {
		if source == nil {
			continue
		}
		if source.Kind != yaml.ScalarNode || !strings.HasPrefix(source.Value, "enc:v1:") {
			legacyMigrationFailed.Store(true)
			log.Printf("ERROR legacy encrypted DNS credentials have an invalid representation")
			return false
		}
		plaintext, decryptErr := DecryptSecretValue(source.Value, key)
		var decoded map[string]string
		decodeErr := json.Unmarshal([]byte(plaintext), &decoded)
		if decryptErr != nil || decodeErr != nil || decoded == nil {
			legacyMigrationFailed.Store(true)
			log.Printf("ERROR legacy encrypted DNS credentials failed validation")
			return false
		}
		for name, value := range decoded {
			if !validDNSCredentialName(name) || yamlNodeMapValue(credentials, name) != nil {
				legacyMigrationFailed.Store(true)
				log.Printf("ERROR legacy encrypted DNS credentials conflict or have an invalid name")
				return false
			}
			if _, exists := pending[name]; exists {
				legacyMigrationFailed.Store(true)
				log.Printf("ERROR legacy encrypted DNS credentials contain duplicate names")
				return false
			}
			pending[name] = value
		}
	}
	if credentials == nil {
		credentials = ensureNodeMapPath(letsencrypt, []string{"dns_credentials"})
	}
	for name, value := range pending {
		setNodePathIfMissing(credentials, []string{name}, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value})
	}
	removeYAMLNodePath(letsencrypt, []string{"credentials_encrypted"})
	removeYAMLNodePath(root, []string{"server", "ssl", "dns01", "credentials_encrypted"})
	return true
}

func validDNSCredentialName(name string) bool {
	if name == "" {
		return false
	}
	for index, char := range name {
		if (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9' && index > 0) || char == '_' {
			continue
		}
		return false
	}
	return true
}

func migrateLogNode(node *yaml.Node) {
	if node == nil {
		return
	}
	for _, kind := range []string{"access", "server", "error", "audit", "security", "debug", "syslog"} {
		if child := yamlNodeMapValue(node, kind); child != nil {
			moveYAMLNode(child, []string{"format"}, []string{"type"})
			moveYAMLNode(child, []string{"filename"}, []string{"file"})
		}
	}
	moveYAMLNode(node, []string{"access_format"}, []string{"access", "type"})
}

func migrateNotificationNode(node *yaml.Node) {
	if node == nil {
		return
	}
	if email := yamlNodeMapValue(node, "email"); email != nil {
		if smtp := yamlNodeMapValue(email, "smtp"); smtp != nil {
			for _, name := range []string{"host", "port", "username", "tls", "password"} {
				destination := "smtp_" + name
				if moveYAMLNode(email, []string{"smtp", name}, []string{destination}) {
					continue
				}
			}
			if len(smtp.Content) == 0 {
				removeYAMLNodePath(email, []string{"smtp"})
			}
		}
	}
}

func migrateLegacyEmail(root, node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	notify := yamlNodeMapValue(root, "notify")
	if notify == nil {
		notify = ensureNodeMapPath(root, []string{"notify"})
	}
	if email := yamlNodeMapValue(node, "smtp"); email != nil {
		for _, name := range []string{"host", "port", "username", "tls", "password"} {
			if value := yamlNodeMapValue(email, name); value != nil {
				setNodePathIfMissing(notify, []string{"email", "smtp_" + name}, value)
				changed = true
			}
		}
	}
	if sender := yamlNodeMapValue(node, "from_name"); sender != nil {
		setNodePathIfMissing(notify, []string{"email", "from_name"}, sender)
		changed = true
	}
	if sender := yamlNodeMapValue(node, "from_email"); sender != nil {
		setNodePathIfMissing(notify, []string{"email", "from_email"}, sender)
		changed = true
	}
	return changed
}

func migrateBrandingNode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	for _, pair := range []struct{ from, to []string }{
		{[]string{"logo_url"}, []string{"logo"}}, {[]string{"favicon_url"}, []string{"favicon"}},
	} {
		moveYAMLNode(node, pair.from, pair.to)
	}
	if color := yamlNodeMapValue(node, "primary_color"); color != nil {
		setNodePathIfMissing(root, []string{"web", "ui", "accent"}, color)
		removeYAMLNodePath(node, []string{"primary_color"})
	}
	if value := yamlNodeMapValue(node, "footer_text"); value != nil {
		setFooterContent(root, value)
		removeYAMLNodePath(node, []string{"footer_text"})
	}
	removeYAMLNodePath(node, []string{"theme_color"})
	removeYAMLNodePath(node, []string{"source_code_url"})
}

func setFooterContent(root, body *yaml.Node) {
	text := body.Value
	format := scalarNode("html")
	content := ensureNodeMapPath(root, []string{"branding", "content", "footer"})
	setNodePathIfMissing(content, []string{"format"}, format)
	setNodePathIfMissing(content, []string{"body"}, scalarNode("<p>"+html.EscapeString(text)+"</p>"))
}

func migratePrivacyNode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	if content := yamlNodeMapValue(node, "content"); content != nil {
		removeYAMLNodePath(node, []string{"content"})
	}
}

func migrateSecurityNode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	for _, pair := range []struct{ from, to []string }{
		{[]string{"hsts"}, []string{"web", "hsts"}}, {[]string{"csrf"}, []string{"web", "csrf"}},
	} {
		moveYAMLNode(root, append([]string{"server", "security"}, pair.from...), pair.to)
	}
	if legacy := yamlNodeMapValue(node, "nel"); legacy != nil {
		webHeaders := ensureNodeMapPath(root, []string{"web", "headers"})
		for index := 0; index+1 < len(legacy.Content); index += 2 {
			setNodePathIfMissing(webHeaders, []string{"nel_" + legacy.Content[index].Value}, legacy.Content[index+1])
		}
		removeYAMLNodePath(node, []string{"nel"})
	}
	if headers := yamlNodeMapValue(node, "headers"); headers != nil {
		if clear := yamlNodeMapValue(headers, "clear_site_data"); clear != nil {
			webHeaders := ensureNodeMapPath(root, []string{"web", "headers"})
			if clear.Kind == yaml.MappingNode {
				for index := 0; index+1 < len(clear.Content); index += 2 {
					setNodePathIfMissing(webHeaders, []string{"clear_site_data_" + clear.Content[index].Value}, clear.Content[index+1])
				}
			} else {
				setNodePathIfMissing(webHeaders, []string{"clear_site_data"}, clear)
			}
			removeYAMLNodePath(headers, []string{"clear_site_data"})
		}
		for index := len(headers.Content) - 2; index >= 0; index -= 2 {
			removeYAMLNodePath(headers, []string{headers.Content[index].Value})
		}
	}
}

func migrateSecurityHeadersNode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	web := ensureNodeMapPath(root, []string{"web"})
	hsts := ensureNodeMapPath(web, []string{"hsts"})
	if value := yamlNodeMapValue(node, "hsts"); value != nil {
		setNodePathIfMissing(hsts, []string{"enabled"}, value)
	}
	if value := yamlNodeMapValue(node, "hsts_max_age"); value != nil {
		setNodePathIfMissing(hsts, []string{"max_age_seconds"}, value)
	}
}

func migratePagesNode(root, node *yaml.Node) {
	for _, name := range []string{"about", "privacy", "terms"} {
		if old := yamlNodeAtPath(node, []string{name, "content"}); old != nil {
			content := ensureNodeMapPath(root, []string{"branding", "content", name})
			setNodePathIfMissing(content, []string{"format"}, scalarNode("md"))
			setNodePathIfMissing(content, []string{"body"}, old)
			removeYAMLNodePath(node, []string{name, "content"})
		}
	}
}

func migrateSEONode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	for _, pair := range []struct{ from, to []string }{
		{[]string{"default_title"}, []string{"branding", "title"}}, {[]string{"default_description"}, []string{"branding", "description"}},
		{[]string{"opengraph", "image"}, []string{"seo", "og_image"}}, {[]string{"twitter", "site"}, []string{"seo", "twitter_handle"}},
	} {
		if value := yamlNodeAtPath(node, pair.from); value != nil {
			setNodePathIfMissing(root, pair.to, value)
			removeYAMLNodePath(node, pair.from)
		}
	}
	for _, path := range [][]string{{"enabled"}, {"sitemap", "enabled"}, {"feed", "enabled"}, {"opengraph", "description"}} {
		removeYAMLNodePath(node, path)
	}
}

func migrateAdminNode(root, node *yaml.Node) {
	if node == nil {
		return
	}
	if value := yamlNodeAtPath(node, []string{"email"}); value != nil {
		setNodePathIfMissing(root, []string{"contact", "admin", "email"}, value)
	}
	removeYAMLNodePath(node, []string{"path"})
	for _, key := range []string{"password", "token", "username", "two_factor"} {
		removeYAMLNodePath(node, []string{key})
	}
}

func migrateLegacySchedule(root, node *yaml.Node) bool {
	if node == nil || node.Kind != yaml.MappingNode {
		return false
	}
	known := defaultSchedulerConfig().Tasks
	changed := false
	for index := 0; index+1 < len(node.Content); index += 2 {
		name, value := node.Content[index].Value, node.Content[index+1]
		if _, ok := known[name]; !ok || value.Kind != yaml.ScalarNode {
			log.Printf("WARN unknown or malformed legacy scheduler task %s", name)
			continue
		}
		setNodePathIfMissing(root, []string{"scheduler", name, "schedule"}, value)
		changed = true
	}
	return changed
}

func migrateHTTPSPort(root, value *yaml.Node) {
	if value == nil || value.Kind != yaml.ScalarNode {
		return
	}
	httpsPort, err := strconv.Atoi(strings.TrimSpace(value.Value))
	if err != nil || httpsPort <= 0 {
		return
	}
	port := yamlNodeAtPath(root, []string{"server", "port"})
	if port == nil || port.Kind != yaml.ScalarNode || strings.Contains(port.Value, ",") {
		return
	}
	portNumber, err := strconv.Atoi(port.Value)
	if err != nil || portNumber <= 0 {
		return
	}
	port.Value = strconv.Itoa(portNumber) + "," + strconv.Itoa(httpsPort)
}

func removeLegacyPaths(root *yaml.Node, paths [][]string) bool {
	changed := false
	for _, path := range paths {
		changed = removeYAMLNodePath(root, path) || changed
	}
	return changed
}

func yamlNodeMapValue(node *yaml.Node, key string) *yaml.Node {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == key {
			return node.Content[index+1]
		}
	}
	return nil
}

func yamlNodeAtPath(node *yaml.Node, path []string) *yaml.Node {
	for _, key := range path {
		node = yamlNodeMapValue(node, key)
		if node == nil {
			return nil
		}
	}
	return node
}

func ensureNodeMapPath(root *yaml.Node, path []string) *yaml.Node {
	node := root
	for _, key := range path {
		child := yamlNodeMapValue(node, key)
		if child == nil {
			child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
			node.Content = append(node.Content, scalarNode(key), child)
		}
		node = child
	}
	return node
}

func scalarNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func setNodePathIfMissing(root *yaml.Node, path []string, value *yaml.Node) bool {
	if value == nil || len(path) == 0 {
		return false
	}
	parent := ensureNodeMapPath(root, path[:len(path)-1])
	if yamlNodeMapValue(parent, path[len(path)-1]) != nil {
		return false
	}
	parent.Content = append(parent.Content, scalarNode(path[len(path)-1]), value)
	return true
}

func moveYAMLNode(root *yaml.Node, from, to []string) bool {
	value := yamlNodeAtPath(root, from)
	if value == nil || len(from) == 0 || len(to) == 0 {
		return false
	}
	parent := ensureNodeMapPath(root, to[:len(to)-1])
	if existing := yamlNodeMapValue(parent, to[len(to)-1]); existing != nil {
		mergeYAMLNodeMap(existing, value)
	} else {
		parent.Content = append(parent.Content, scalarNode(to[len(to)-1]), value)
	}
	return removeYAMLNodePath(root, from)
}

func normalizeConfigTail(root *yaml.Node, path []string) bool {
	if root == nil || root.Kind != yaml.MappingNode {
		return false
	}
	changed := false
	if len(path) == 3 {
		for index := 0; index+1 < len(root.Content); index += 2 {
			key, value := root.Content[index], root.Content[index+1]
			if value.Kind != yaml.MappingNode || isLanguageMapPath(append(path, key.Value)) || !hasNestedMap(value) {
				continue
			}
			flattened := flattenTailNode(value, key.Value)
			root.Content = append(root.Content[:index], root.Content[index+2:]...)
			for childIndex := 0; childIndex+1 < len(flattened.Content); childIndex += 2 {
				name := flattened.Content[childIndex].Value
				if yamlNodeMapValue(root, name) == nil {
					root.Content = append(root.Content, flattened.Content[childIndex], flattened.Content[childIndex+1])
				}
			}
			index = -2
			changed = true
		}
	}
	for index := 0; index+1 < len(root.Content); index += 2 {
		key, value := root.Content[index], root.Content[index+1]
		if value.Kind == yaml.MappingNode {
			changed = normalizeConfigTail(value, append(path, key.Value)) || changed
		}
	}
	return changed
}

func isLanguageMapPath(path []string) bool {
	if len(path) == 4 && path[0] == "branding" && path[1] == "content" && path[3] == "body" {
		return true
	}
	return len(path) == 2 && path[0] == "branding" && (path[1] == "tagline" || path[1] == "description")
}

func hasNestedMap(node *yaml.Node) bool {
	for index := 1; index < len(node.Content); index += 2 {
		if node.Content[index].Kind == yaml.MappingNode {
			return true
		}
	}
	return false
}

func flattenTailNode(node *yaml.Node, prefix string) *yaml.Node {
	if node.Kind != yaml.MappingNode {
		return node
	}
	result := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		name := prefix + "_" + key.Value
		if value.Kind == yaml.MappingNode {
			flattened := flattenTailNode(value, name)
			for nestedIndex := 0; nestedIndex+1 < len(flattened.Content); nestedIndex += 2 {
				result.Content = append(result.Content, flattened.Content[nestedIndex], flattened.Content[nestedIndex+1])
			}
			continue
		}
		result.Content = append(result.Content, scalarNode(name), value)
	}
	return result
}

func mergeYAMLNodeMap(target, source *yaml.Node) {
	if target == nil || source == nil || target.Kind != yaml.MappingNode || source.Kind != yaml.MappingNode {
		return
	}
	for index := 0; index+1 < len(source.Content); index += 2 {
		key, value := source.Content[index], source.Content[index+1]
		if current := yamlNodeMapValue(target, key.Value); current != nil {
			mergeYAMLNodeMap(current, value)
			continue
		}
		target.Content = append(target.Content, key, value)
	}
}

func removeYAMLNodePath(node *yaml.Node, path []string) bool {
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
		if !removeYAMLNodePath(child, path[1:]) {
			return false
		}
		if child.Kind == yaml.MappingNode && len(child.Content) == 0 {
			node.Content = append(node.Content[:index], node.Content[index+2:]...)
		}
		return true
	}
	return false
}

func writeMergedSecrets(path string, document map[string]interface{}) error {
	stored := document
	if filepath.Base(path) == "secrets.yml" {
		stored = canonicalSecretsDocument(document)
	}
	content, err := yaml.Marshal(stored)
	if err != nil {
		return err
	}
	return atomicWriteConfig(path, content, 0600)
}

func readYAMLMapIfExists(path string) (map[string]interface{}, error) {
	content, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]interface{}{}, nil
	}
	if err != nil {
		return nil, err
	}
	var document map[string]interface{}
	if err := yaml.Unmarshal(content, &document); err != nil {
		return nil, err
	}
	if document == nil {
		document = map[string]interface{}{}
	}
	name := filepath.Base(path)
	if name == "secrets.yml" || name == "secrets.yml.new" {
		normalizeSecretsDocument(document)
	}
	return document, nil
}

func normalizeSecretsDocument(document map[string]interface{}) {
	for _, pair := range [][2][]string{
		{{"security"}, {"server", "security"}}, {{"db"}, {"server", "database"}},
		{{"cache"}, {"server", "cache"}}, {{"ssl"}, {"server", "ssl"}},
		{{"metrics"}, {"server", "metrics"}}, {{"notify", "email", "smtp_password"}, {"server", "notifications", "email", "smtp", "password"}},
		{{"page", "contact", "captcha_secret_key"}, {"server", "pages", "contact", "captcha_secret_key"}},
		{{"backup", "encryption", "password"}, {"server", "backup", "encryption_password"}},
	} {
		if value, ok := removeYAMLPath(document, pair[0]); ok {
			setYAMLPathOverride(document, pair[1], value)
		}
	}
	for _, name := range []string{"prometheus", "grafana"} {
		for _, path := range [][]string{{"metrics", name, "token"}, {"server", "metrics", name, "token"}} {
			if value, ok := removeYAMLPath(document, path); ok {
				setYAMLPathOverride(document, []string{"server", "metrics", "auth", "tokens", name}, value)
			}
		}
	}
	for _, path := range [][]string{{"metrics", "loki", "token", "pull"}, {"server", "metrics", "loki", "token", "pull"}, {"server", "metrics", "loki", "token"}} {
		if value, ok := removeYAMLPath(document, path); ok {
			setYAMLPathOverride(document, []string{"server", "metrics", "auth", "tokens", "loki"}, value)
		}
	}
	contact, ok := asYAMLMap(getYAMLPathValue(document, []string{"contact"}))
	if ok {
		for role, raw := range contact {
			roleMap, valid := asYAMLMap(raw)
			if !valid {
				continue
			}
			for key, value := range roleMap {
				if strings.HasPrefix(key, "webhooks_") {
					setYAMLPathOverride(document, []string{"server", "contact", role, "webhooks", strings.TrimPrefix(key, "webhooks_")}, value)
				}
			}
		}
	}
}

func canonicalSecretsDocument(document map[string]interface{}) map[string]interface{} {
	result := cloneSecretMap(document)
	if tokens, ok := asYAMLMap(removeYAMLPathMap(result, []string{"server", "metrics", "auth", "tokens"})); ok {
		for name, token := range tokens {
			if name == "loki" {
				setYAMLPathOverride(result, []string{"metrics", "loki", "token", "pull"}, token)
			} else {
				setYAMLPathOverride(result, []string{"metrics", name, "token"}, token)
			}
		}
	}
	for _, pair := range [][2][]string{
		{{"server", "security"}, {"security"}}, {{"server", "database"}, {"db"}},
		{{"server", "cache"}, {"cache"}}, {{"server", "ssl"}, {"ssl"}},
		{{"server", "metrics"}, {"metrics"}}, {{"server", "notifications", "email", "smtp", "password"}, {"notify", "email", "smtp_password"}},
		{{"server", "pages", "contact", "captcha_secret_key"}, {"page", "contact", "captcha_secret_key"}},
		{{"server", "backup", "encryption_password"}, {"backup", "encryption", "password"}},
	} {
		if value, ok := removeYAMLPath(result, pair[0]); ok {
			setYAMLPathOverride(result, pair[1], value)
		}
	}
	if server, ok := asYAMLMap(result["server"]); ok && len(server) == 0 {
		delete(result, "server")
	}
	if contact, ok := asYAMLMap(removeMapValue(result, "server", "contact")); ok {
		for role, raw := range contact {
			roleMap, valid := asYAMLMap(raw)
			if !valid {
				continue
			}
			if hooks, ok := asYAMLMap(roleMap["webhooks"]); ok {
				for transport, value := range hooks {
					roleMap["webhooks_"+transport] = value
				}
				delete(roleMap, "webhooks")
				setYAMLPathOverride(result, []string{"contact", role}, roleMap)
			}
		}
	}
	return result
}

func removeYAMLPathMap(document map[string]interface{}, path []string) interface{} {
	value, _ := removeYAMLPath(document, path)
	return value
}

func cloneSecretMap(source map[string]interface{}) map[string]interface{} {
	result := make(map[string]interface{}, len(source))
	for key, value := range source {
		if nested, ok := asYAMLMap(value); ok {
			result[key] = cloneSecretMap(nested)
		} else {
			result[key] = value
		}
	}
	return result
}

func removeMapValue(document map[string]interface{}, path ...string) interface{} {
	value, _ := removeYAMLPath(document, path)
	return value
}

func asYAMLMap(value interface{}) (map[string]interface{}, bool) {
	result, ok := value.(map[string]interface{})
	return result, ok
}

func getYAMLPathValue(document map[string]interface{}, path []string) interface{} {
	value, _ := getYAMLPath(document, path)
	return value
}

func getYAMLPath(document map[string]interface{}, path []string) (interface{}, bool) {
	var current interface{} = document
	for _, key := range path {
		mapping, ok := asYAMLMap(current)
		if !ok {
			return nil, false
		}
		value, exists := mapping[key]
		if !exists {
			return nil, false
		}
		current = value
	}
	return current, true
}

func removeYAMLPath(document map[string]interface{}, path []string) (interface{}, bool) {
	if len(path) == 0 {
		return nil, false
	}
	parent, ok := getYAMLPath(document, path[:len(path)-1])
	if !ok {
		return nil, false
	}
	mapping, ok := asYAMLMap(parent)
	if !ok {
		return nil, false
	}
	value, exists := mapping[path[len(path)-1]]
	delete(mapping, path[len(path)-1])
	return value, exists
}

func setYAMLPathOverride(document map[string]interface{}, path []string, value interface{}) {
	if len(path) == 0 {
		return
	}
	current := document
	for _, key := range path[:len(path)-1] {
		next, ok := asYAMLMap(current[key])
		if !ok {
			next = map[string]interface{}{}
			current[key] = next
		}
		current = next
	}
	current[path[len(path)-1]] = value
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

func atomicWriteConfig(path string, content []byte, mode os.FileMode) error {
	directory := filepath.Dir(path)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	temporary, err := os.CreateTemp(directory, ".config-*.tmp")
	if err != nil {
		return err
	}
	tmp := temporary.Name()
	defer func() { _ = os.Remove(tmp) }()
	if err := temporary.Chmod(mode); err != nil {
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
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDirectory(directory)
}

func syncDirectory(directory string) error {
	handle, err := os.Open(directory)
	if err != nil {
		return err
	}
	if err := handle.Sync(); err != nil {
		_ = handle.Close()
		return err
	}
	return handle.Close()
}
