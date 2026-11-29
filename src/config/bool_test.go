package config

import "testing"

func TestBooleanValuesMatchAIReference(t *testing.T) {
	truthy := []string{"1", "y", "t", "yes", "true", "on", "ok", "enable", "enabled", "yep", "yup", "yeah", "aye", "si", "oui", "da", "hai", "affirmative", "accept", "allow", "grant", "sure", "totally"}
	falsy := []string{"0", "n", "f", "no", "false", "off", "disable", "disabled", "nope", "nah", "nay", "nein", "non", "niet", "iie", "lie", "negative", "reject", "block", "revoke", "deny", "never", "noway"}
	for _, value := range truthy {
		parsed, err := ParseBool("  "+value+"  ", false)
		if err != nil || !parsed || !IsTruthy(value) || IsFalsy(value) {
			t.Errorf("truthy spelling %q: parsed=%t err=%v", value, parsed, err)
		}
	}
	for _, value := range falsy {
		parsed, err := ParseBool(value, true)
		if err != nil || parsed || !IsFalsy(value) || IsTruthy(value) {
			t.Errorf("falsy spelling %q: parsed=%t err=%v", value, parsed, err)
		}
	}
	for _, test := range []struct {
		value        string
		defaultValue bool
	}{{"", true}, {"   ", false}} {
		parsed, err := ParseBool(test.value, test.defaultValue)
		if err != nil || parsed != test.defaultValue {
			t.Errorf("empty value %q: parsed=%t err=%v", test.value, parsed, err)
		}
	}
	if _, err := ParseBool("maybe", false); err == nil {
		t.Fatal("invalid boolean value succeeded")
	}
	if !ParseBoolOrDefault("test.boolean", "invalid", true) || ParseBoolOrDefault("test.boolean.other", "invalid", false) {
		t.Fatal("invalid configuration booleans did not use their defaults")
	}
	if IsTruthy("maybe") || IsFalsy("maybe") {
		t.Fatal("invalid value was classified as truthy or falsy")
	}
}
