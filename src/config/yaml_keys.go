package config

import (
	"fmt"
	"log"
	"path/filepath"
	"reflect"
	"strings"

	"gopkg.in/yaml.v3"
)

var yamlUnmarshalerType = reflect.TypeOf((*yaml.Unmarshaler)(nil)).Elem()

var schedulerTaskNames = map[string]struct{}{
	"backup_daily": {}, "backup_hourly": {}, "blocklist_update": {}, "cookie_key_rotation": {},
	"cve_update": {}, "database_check": {}, "disk_check": {}, "geoip_update": {},
	"health_probe": {}, "healthcheck_self": {}, "i2p_health": {}, "ip_block_cleanup": {},
	"keyserver_retry": {}, "log_rotation": {}, "public_ip_refresh": {}, "security_cleanup": {},
	"ssl_renewal": {}, "token_cleanup": {}, "tor_health": {}, "update_check": {},
}

func decodeConfigYAML(file string, content []byte, target interface{}) error {
	if _, ok := target.(*Config); ok {
		if normalized, changed, err := normalizeLegacyConfigYAML(content, filepath.Dir(file)); err != nil {
			legacyMigrationFailed.Store(true)
			log.Printf("WARN could not normalize legacy configuration in %s: %v", file, err)
		} else if changed {
			content = normalized
		}
	}
	var document yaml.Node
	if err := yaml.Unmarshal(content, &document); err != nil {
		return err
	}
	if len(document.Content) == 0 || document.Content[0].Tag == "!!null" {
		return nil
	}
	if configuration, ok := target.(*Config); ok && (yamlNodeHasPath(document.Content[0], "i18n", "default_language") || yamlNodeHasPath(document.Content[0], "server", "i18n", "default_language")) {
		configuration.Server.I18N.DefaultLanguageConfigured = true
	}
	value := reflect.ValueOf(target)
	if value.Kind() != reflect.Pointer || value.IsNil() {
		return nil
	}
	return applyConfigYAMLNode(file, document.Content[0], value.Elem(), "")
}

func yamlNodeHasPath(node *yaml.Node, path ...string) bool {
	if node == nil || len(path) == 0 {
		return len(path) == 0
	}
	if node.Kind == yaml.DocumentNode && len(node.Content) > 0 {
		return yamlNodeHasPath(node.Content[0], path...)
	}
	if node.Kind != yaml.MappingNode {
		return false
	}
	for index := 0; index+1 < len(node.Content); index += 2 {
		key, value := node.Content[index], node.Content[index+1]
		if key.Kind != yaml.ScalarNode || key.Value != path[0] {
			continue
		}
		if len(path) == 1 {
			return true
		}
		return yamlNodeHasPath(value, path[1:]...)
	}
	return false
}

func applyConfigYAMLNode(file string, node *yaml.Node, target reflect.Value, prefix string) error {
	if node == nil {
		return nil
	}
	if target.Kind() == reflect.Pointer {
		if target.IsNil() {
			target.Set(reflect.New(target.Type().Elem()))
		}
		return applyConfigYAMLNode(file, node, target.Elem(), prefix)
	}
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	if node.Tag == "!!null" {
		warnInvalidConfig(file, node, prefix, "null is not a valid configuration value")
		return nil
	}
	if target.CanAddr() && target.Addr().Type().Implements(yamlUnmarshalerType) {
		candidate := reflect.New(target.Type())
		candidate.Elem().Set(target)
		if err := node.Decode(candidate.Interface()); err != nil {
			warnInvalidConfig(file, node, prefix, err.Error())
			return nil
		}
		target.Set(candidate.Elem())
		return nil
	}
	switch target.Kind() {
	case reflect.Struct:
		if node.Kind != yaml.MappingNode {
			warnInvalidConfig(file, node, prefix, "expected a mapping")
			return nil
		}
		counts := make(map[string]int, len(node.Content)/2)
		for index := 0; index+1 < len(node.Content); index += 2 {
			if node.Content[index].Kind == yaml.ScalarNode {
				counts[node.Content[index].Value]++
			}
		}
		reportedDuplicate := make(map[string]bool)
		for index := 0; index+1 < len(node.Content); index += 2 {
			key, value := node.Content[index], node.Content[index+1]
			if key.Kind != yaml.ScalarNode {
				continue
			}
			name := key.Value
			path := joinConfigPath(prefix, name)
			if counts[name] > 1 {
				if !reportedDuplicate[name] {
					log.Printf("WARN duplicate configuration key %s:%d: %s; using the default", file, key.Line, path)
					reportedDuplicate[name] = true
				}
				continue
			}
			if target.Type().Name() == "SchedulerConfig" {
				if name == "tasks" {
					field := target.FieldByName("Tasks")
					if err := applyConfigYAMLNode(file, value, field, path); err != nil {
						return err
					}
					continue
				}
				if _, taskName := schedulerTaskNames[name]; taskName {
					tasks := target.FieldByName("Tasks")
					if tasks.IsNil() {
						tasks.Set(reflect.MakeMap(tasks.Type()))
					}
					mapKey := reflect.ValueOf(name).Convert(tasks.Type().Key())
					candidate := reflect.New(tasks.Type().Elem()).Elem()
					if previous := tasks.MapIndex(mapKey); previous.IsValid() {
						candidate.Set(previous)
					}
					if err := applyConfigYAMLNode(file, value, candidate, path); err != nil {
						return err
					}
					tasks.SetMapIndex(mapKey, candidate)
					continue
				}
			}
			field := yamlField(target, name)
			if !field.IsValid() || !field.CanSet() {
				log.Printf("WARN unknown configuration key %s:%d: %s", file, key.Line, path)
				continue
			}
			if err := applyConfigYAMLNode(file, value, field, path); err != nil {
				return err
			}
		}
	case reflect.Map:
		if node.Kind != yaml.MappingNode || target.Type().Key().Kind() != reflect.String {
			warnInvalidConfig(file, node, prefix, "expected a string-keyed mapping")
			return nil
		}
		if target.IsNil() {
			target.Set(reflect.MakeMap(target.Type()))
		}
		counts := make(map[string]int, len(node.Content)/2)
		for index := 0; index+1 < len(node.Content); index += 2 {
			if node.Content[index].Kind == yaml.ScalarNode {
				counts[node.Content[index].Value]++
			}
		}
		reportedDuplicate := make(map[string]bool)
		for index := 0; index+1 < len(node.Content); index += 2 {
			key, value := node.Content[index], node.Content[index+1]
			if key.Kind != yaml.ScalarNode {
				continue
			}
			name := key.Value
			path := joinConfigPath(prefix, name)
			if counts[name] > 1 {
				if !reportedDuplicate[name] {
					log.Printf("WARN duplicate configuration key %s:%d: %s; using the default", file, key.Line, path)
					reportedDuplicate[name] = true
				}
				continue
			}
			old := target.MapIndex(reflect.ValueOf(name).Convert(target.Type().Key()))
			candidate := reflect.New(target.Type().Elem()).Elem()
			if old.IsValid() {
				candidate.Set(old)
			}
			if err := applyConfigYAMLNode(file, value, candidate, path); err != nil {
				return err
			}
			target.SetMapIndex(reflect.ValueOf(name).Convert(target.Type().Key()), candidate)
		}
	default:
		if target.Kind() == reflect.Bool {
			parsed, err := ParseBool(node.Value, target.Bool())
			if err != nil || node.Kind != yaml.ScalarNode {
				if err == nil {
					err = fmt.Errorf("expected a boolean scalar")
				}
				warnInvalidConfig(file, node, prefix, err.Error())
				return nil
			}
			target.SetBool(parsed)
			return nil
		}
		candidate := reflect.New(target.Type())
		if err := node.Decode(candidate.Interface()); err != nil {
			warnInvalidConfig(file, node, prefix, err.Error())
			return nil
		}
		target.Set(candidate.Elem())
	}
	return nil
}

func yamlField(target reflect.Value, name string) reflect.Value {
	if target.Type() == reflect.TypeOf(Config{}) {
		if name == "config" {
			return target.FieldByName("ConfigDir")
		}
		server := target.FieldByName("Server")
		aliases := map[string]string{
			"db": "Database", "database": "Database", "cache": "Cache",
			"ssl": "SSL", "metrics": "Metrics", "tor": "Tor", "i2p": "I2P",
			"log": "Logging", "scheduler": "Scheduler", "notify": "Notifications",
			"backup": "Backup", "security": "Security", "privacy": "Privacy",
			"tracking": "Tracking", "contact": "Contact", "page": "Pages",
			"limit": "RateLimit", "rate_limit": "RateLimit", "update": "Update",
			"tokens": "Tokens", "geoip": "GeoIP", "proxy": "TrustedProxies",
			"i18n": "I18N", "branding": "Branding",
		}
		if fieldName, ok := aliases[name]; ok {
			return server.FieldByName(fieldName)
		}
	}
	if target.Type().Name() == "WebConfig" && name == "cors" {
		return target.FieldByName("Security").FieldByName("CORS")
	}
	if target.Type().Name() == "EmailConfig" {
		fields := map[string][2]string{
			"smtp_host": {"SMTP", "Host"}, "smtp_port": {"SMTP", "Port"},
			"smtp_username": {"SMTP", "Username"}, "smtp_password": {"SMTP", "Password"},
			"smtp_tls": {"SMTP", "TLS"}, "from_name": {"From", "Name"},
			"from_email": {"From", "Email"},
		}
		if field, ok := fields[name]; ok {
			return target.FieldByName(field[0]).FieldByName(field[1])
		}
	}
	if target.Type().Name() == "ServerConfig" && name == "logging" {
		return target.FieldByName("Logging")
	}
	typeOf := target.Type()
	for index := 0; index < typeOf.NumField(); index++ {
		fieldType := typeOf.Field(index)
		if !fieldType.IsExported() {
			continue
		}
		tag := strings.Split(fieldType.Tag.Get("yaml"), ",")[0]
		if tag == "-" {
			continue
		}
		if tag == "" {
			tag = strings.ToLower(fieldType.Name)
		}
		if tag == name {
			return target.Field(index)
		}
	}
	return reflect.Value{}
}

func joinConfigPath(prefix, name string) string {
	if prefix == "" {
		return name
	}
	return prefix + "." + name
}

func warnInvalidConfig(file string, node *yaml.Node, key, reason string) {
	log.Printf("WARN invalid configuration value %s:%d: %s; using the default", file, node.Line, key)
}
