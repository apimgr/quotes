package config

import (
	"fmt"
	"log"
	"strings"
	"sync"
)

var boolWarnings sync.Map

var truthyValues = map[string]bool{
	"1": true, "y": true, "t": true, "yes": true, "true": true, "on": true, "ok": true,
	"enable": true, "enabled": true, "yep": true, "yup": true, "yeah": true, "aye": true,
	"si": true, "oui": true, "da": true, "hai": true, "affirmative": true, "accept": true,
	"allow": true, "grant": true, "sure": true, "totally": true,
}

var falsyValues = map[string]bool{
	"0": true, "n": true, "f": true, "no": true, "false": true, "off": true,
	"disable": true, "disabled": true, "nope": true, "nah": true, "nay": true,
	"nein": true, "non": true, "niet": true, "iie": true, "lie": true, "negative": true,
	"reject": true, "block": true, "revoke": true, "deny": true, "never": true, "noway": true,
}

// ParseBool parses the project's accepted case-insensitive boolean spellings.
// Empty input returns defaultValue; any other unknown value returns an error.
func ParseBool(value string, defaultValue bool) (bool, error) {
	value = strings.ToLower(strings.TrimSpace(value))
	if value == "" {
		return defaultValue, nil
	}
	if truthyValues[value] {
		return true, nil
	}
	if falsyValues[value] {
		return false, nil
	}
	return false, fmt.Errorf("invalid boolean value %q", value)
}

// ParseBoolOrDefault is for configuration input: an invalid value warns once
// for that key and uses the supplied default.
func ParseBoolOrDefault(name, value string, defaultValue bool) bool {
	parsed, err := ParseBool(value, defaultValue)
	if err == nil {
		return parsed
	}
	warningKey := name + "\x00" + value
	if _, loaded := boolWarnings.LoadOrStore(warningKey, struct{}{}); !loaded {
		log.Printf("WARN invalid boolean configuration setting %s; using default %t", name, defaultValue)
	}
	return defaultValue
}

// IsTruthy reports whether value matches one of the accepted true spellings.
func IsTruthy(value string) bool {
	return truthyValues[strings.ToLower(strings.TrimSpace(value))]
}

// IsFalsy reports whether value matches one of the accepted false spellings.
func IsFalsy(value string) bool {
	return falsyValues[strings.ToLower(strings.TrimSpace(value))]
}
