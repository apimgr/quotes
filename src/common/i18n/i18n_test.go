package i18n

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"
)

var placeholderPattern = regexp.MustCompile(`\{[a-zA-Z][a-zA-Z0-9_]*\}`)
var templateTranslationKeyPattern = regexp.MustCompile(`\b(t|tf|tp)\s+[^\s]+\s+"([a-z0-9_.]+)"\s*\}\}`)
var goTranslationKeyPatterns = []*regexp.Regexp{
	regexp.MustCompile(`i18n\.(?:Translate|Format|TranslatePlural(?:Formatted|OtherFormatted)?)\([^,]+,\s*"([a-z0-9_.]+)"\s*(?:,|\))`),
	regexp.MustCompile(`\b(?:t|tf|tp)\([^,]+,\s*"([a-z0-9_.]+)"\s*(?:,|\))`),
	regexp.MustCompile(`clientText(?:Format)?\(\s*"([a-z0-9_.]+)"\s*(?:,|\))`),
	regexp.MustCompile(`serverCLIText\(\s*"([a-z0-9_.]+)"\s*(?:,|\))`),
}
var serverCLIErrorKeyPattern = regexp.MustCompile(`serverCLIError\(\s*"([a-z0-9_.]+)"\s*,`)
var serviceTranslationKeyPattern = regexp.MustCompile(`serviceText(?:Format)?\(\s*"([a-z0-9_.]+)"\s*(?:,|\))`)
var hardcodedHTTPErrorPattern = regexp.MustCompile(`http\.Error\([^,]+,\s*"`)
var javascriptPWAKeyPattern = regexp.MustCompile(`messages\.([a-z][a-z0-9_]*)`)
var javascriptTranslationKeyPattern = regexp.MustCompile(`\b(?:t|translate)\(['"]([a-z0-9_.]+)['"]\)`)

func TestKeyConsistency(t *testing.T) {
	english := normalizedMessageKeys(messageKeys(t, "en"))
	for _, lang := range registry {
		got := normalizedMessageKeys(messageKeys(t, lang.Code))
		if !reflect.DeepEqual(english, got) {
			t.Errorf("%s message keys differ from en.json", lang.Code)
		}
		validateLocaleValues(t, lang.Code)
	}
}

func TestLocalesFS(t *testing.T) {
	entries, err := os.ReadDir("locales")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != len(registry) {
		t.Fatalf("locale files = %d, registry languages = %d", len(entries), len(registry))
	}
	for _, lang := range registry {
		if _, ok := LocaleJSON(lang.Code); !ok {
			t.Errorf("missing embedded %s locale", lang.Code)
		}
	}
}

func TestRequiredDynamicTranslationKeys(t *testing.T) {
	for _, collection := range []string{"quotes", "anime", "chucknorris", "dadjokes", "programming"} {
		if got := Translate("en", "category."+collection); got == "category."+collection {
			t.Errorf("missing category translation for %q", collection)
		}
	}
	keys := []string{
		"plurals.duration.seconds", "plurals.duration.minutes", "plurals.duration.hours", "plurals.duration.days",
		"plurals.size.bytes", "plurals.size.kilobytes", "plurals.size.megabytes", "plurals.size.gigabytes", "plurals.size.terabytes",
	}
	for _, lang := range registry {
		for _, key := range keys {
			message, ok := lookupPlural(lang.Code, key)
			if !ok {
				t.Errorf("%s is missing required plural message %s", lang.Code, key)
				continue
			}
			for _, category := range lang.Plurals {
				if message[category] == "" {
					t.Errorf("%s plural message %s is missing category %s", lang.Code, key, category)
				}
			}
		}
	}
}

func TestTemplateAndJavaScriptKeysExistInEnglish(t *testing.T) {
	templateRoot := filepath.Join("..", "..", "server", "template")
	err := filepath.WalkDir(templateRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || filepath.Ext(path) != ".tmpl" {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, match := range templateTranslationKeyPattern.FindAllSubmatch(content, -1) {
			key := string(match[2])
			if !translationExists("en", key) {
				t.Errorf("%s references missing English translation %q", path, key)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	sourceRoot := filepath.Join("..", "..")
	err = filepath.WalkDir(sourceRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == "vendor" || entry.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".go" || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if hardcodedHTTPErrorPattern.Match(content) {
			t.Errorf("%s contains a hardcoded http.Error response; use a translated errors.* key", path)
		}
		for _, pattern := range goTranslationKeyPatterns {
			for _, match := range pattern.FindAllSubmatch(content, -1) {
				key := string(match[1])
				if !translationExists("en", key) {
					t.Errorf("%s references missing English translation %q", path, key)
				}
			}
		}
		for _, match := range serverCLIErrorKeyPattern.FindAllSubmatch(content, -1) {
			key := "cli.server.errors." + string(match[1])
			if Translate("en", key) == key {
				t.Errorf("%s references missing English translation %q", path, key)
			}
		}
		for _, match := range serviceTranslationKeyPattern.FindAllSubmatch(content, -1) {
			key := "cli.server.service." + string(match[1])
			if Translate("en", key) == key {
				t.Errorf("%s references missing English translation %q", path, key)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	javascriptPath := filepath.Join("..", "..", "server", "static", "js", "app.js")
	javascript, err := os.ReadFile(javascriptPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range javascriptPWAKeyPattern.FindAllSubmatch(javascript, -1) {
		key := "pwa." + string(match[1])
		if Translate("en", key) == key {
			t.Errorf("%s references missing English translation %q", javascriptPath, key)
		}
	}
	for _, match := range javascriptTranslationKeyPattern.FindAllSubmatch(javascript, -1) {
		key := string(match[1])
		if Translate("en", key) == key {
			t.Errorf("%s references missing English translation %q", javascriptPath, key)
		}
	}
}

func TestLanguageFallbackAndTranslation(t *testing.T) {
	languages := Languages()
	if len(languages) != len(registry) || languages[0].Code != "en" {
		t.Fatalf("Languages() = %#v", languages)
	}
	languages[0].Code = "changed"
	if Languages()[0].Code != "en" {
		t.Fatal("Languages() exposed mutable registry storage")
	}
	if !IsSupported("fr") || IsSupported("ko") {
		t.Fatal("IsSupported returned an incorrect language result")
	}
	if got := Normalize("fr-CA"); got != "fr" {
		t.Fatalf("Normalize(fr-CA) = %q", got)
	}
	if got := Normalize("ko"); got != "" {
		t.Fatalf("Normalize(ko) = %q", got)
	}
	if got := Translate("es", "prefs.title"); got != "Preferencias" {
		t.Fatalf("Spanish title = %q", got)
	}
	if got := Translate("es", "missing.key"); got != "missing.key" {
		t.Fatalf("missing translation = %q", got)
	}
	if got := Format("en", "common.theme_current", map[string]string{"theme": "dark"}); got != "Switch theme (currently dark)" {
		t.Fatalf("Format() = %q", got)
	}
	if content, ok := LocaleJSON("unknown"); ok || content != nil {
		t.Fatalf("unknown locale JSON = (%q, %t)", content, ok)
	}
	if got := Direction("ar"); got != "rtl" {
		t.Fatalf("Arabic direction = %q", got)
	}
}

func TestLocalizedTimeFormattingUsesExplicitAndRequestZones(t *testing.T) {
	instant := time.Date(2024, time.December, 31, 23, 30, 0, 0, time.UTC)
	if got := FormatTimeInZone(instant, "en", "America/New_York"); got != "12/31/2024 6:30 PM" {
		t.Fatalf("New York time = %q", got)
	}
	if got := FormatTimeInZone(instant, "ar", "UTC"); got != "٣١/١٢/٢٠٢٤ ١١:٣٠ م" {
		t.Fatalf("Arabic UTC time = %q", got)
	}
	t.Setenv("TZ", "Asia/Tokyo")
	if got := FormatTime(&http.Request{Host: "quotes.example"}, instant, "en"); got != "01/01/2025 8:30 AM" {
		t.Fatalf("configured server time = %q", got)
	}
	if got := FormatTime(&http.Request{Host: "quotes.example.onion"}, instant, "en"); got != "12/31/2024 11:30 PM" {
		t.Fatalf("Tor time = %q", got)
	}
	if got := FormatTime(&http.Request{Host: "quotes.example.onion:80"}, instant, "en"); got != "12/31/2024 11:30 PM" {
		t.Fatalf("Tor time with port = %q", got)
	}
	if got := FormatTimeInZone(instant, "en", "invalid/zone"); got != "12/31/2024 11:30 PM" {
		t.Fatalf("invalid timezone fallback = %q", got)
	}
}

func TestLanguageResolutionPriorityAndAvailability(t *testing.T) {
	for _, test := range []struct {
		name, query, cookie, acceptLanguage, want string
	}{
		{"query wins", "es", "fr", "de", "es"},
		{"cookie wins over header", "", "fr-CA", "de", "fr"},
		{"regional header uses base language", "", "", "de;q=0.5,fr-CA;q=0.9", "fr"},
		{"unsupported language defaults to English", "ko", "", "ko", "en"},
		{"malformed header defaults to English", "", "", "%%invalid%%", "en"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := Resolve(test.query, test.cookie, test.acceptLanguage); got != test.want {
				t.Fatalf("Resolve() = %q, want %q", got, test.want)
			}
		})
	}
	for _, test := range []struct {
		name, query, cookie, acceptLanguage, defaultLanguage string
		available                                            []string
		want                                                 string
	}{
		{"enabled query wins", "fr", "de", "es", "en", []string{"en", "fr"}, "fr"},
		{"disabled query defaults to English", "de", "", "", "fr", []string{"fr"}, "en"},
		{"enabled cookie wins over header", "", "fr-CA", "de", "en", []string{"en", "fr"}, "fr"},
		{"enabled header wins over default", "", "", "it", "en", []string{"en", "it"}, "it"},
		{"unsupported header defaults to English", "", "", "ko", "fr", []string{"fr", "de"}, "en"},
		{"unsupported default falls back to English", "", "", "", "ko", []string{"en", "fr"}, "en"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := ResolveAvailable(test.query, test.cookie, test.acceptLanguage, test.defaultLanguage, test.available); got != test.want {
				t.Fatalf("ResolveAvailable() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestPluralTranslationFallbackAndFormatting(t *testing.T) {
	for _, test := range []struct {
		name, language string
		count          int
		want           string
	}{
		{"English one", "en", 1, "1 result"},
		{"English other", "en", 2, "2 results"},
		{"French zero follows one", "fr", 0, "0 résultat"},
		{"Arabic zero", "ar", 0, "0 نتيجة"},
		{"Arabic one", "ar", 1, "نتيجة واحدة"},
		{"Arabic two", "ar", 2, "نتيجتان"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := TranslatePlural(test.language, "plurals.results", test.count); got != test.want {
				t.Fatalf("TranslatePlural() = %q, want %q", got, test.want)
			}
		})
	}
	for _, count := range []int{3, 11, 100} {
		got := TranslatePlural("ar", "plurals.results", count)
		if !strings.Contains(got, "نتيجة") && !strings.Contains(got, "نتائج") {
			t.Errorf("Arabic plural category for %d returned %q", count, got)
		}
	}
	if got := TranslatePlural("unsupported", "plurals.results", 2); got != "2 results" {
		t.Fatalf("unsupported-language plural fallback = %q", got)
	}
	if got := TranslatePlural("en", "plurals.missing", 2); got != "plurals.missing" {
		t.Fatalf("missing plural translation = %q", got)
	}
	if got := TranslateFormat("es", "common.theme_current", map[string]string{"theme": "oscuro"}); got != "Cambiar tema (actual: oscuro)" {
		t.Fatalf("TranslateFormat() = %q", got)
	}
	if got := TranslatePluralFormatted("es", "plurals.results", 2, "1.234"); got != "1.234 resultados" {
		t.Fatalf("TranslatePluralFormatted() = %q", got)
	}
	if got := TranslatePluralFormatted("fr", "plurals.missing", 2, "2"); got != "plurals.missing" {
		t.Fatalf("missing formatted plural = %q", got)
	}
	if got := TranslatePluralOtherFormatted("es", "plurals.results", "9"); got != "9 resultados" {
		t.Fatalf("TranslatePluralOtherFormatted() = %q", got)
	}
	if got := TranslatePluralOtherFormatted("unsupported", "plurals.results", "9"); got != "9 results" {
		t.Fatalf("unsupported-language other plural fallback = %q", got)
	}
	if got := TranslatePluralOtherFormatted("en", "plurals.missing", "9"); got != "plurals.missing" {
		t.Fatalf("missing other plural fallback = %q", got)
	}
}

func messageKeys(t *testing.T, code string) []string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("locales", code+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(content, &data); err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0)
	flattenKeys("", data, &keys)
	sort.Strings(keys)
	return keys
}

func normalizedMessageKeys(keys []string) []string {
	pluralCategories := map[string]bool{"zero": true, "one": true, "two": true, "few": true, "many": true, "other": true}
	set := make(map[string]bool, len(keys))
	for _, key := range keys {
		if strings.HasPrefix(key, "plurals.") {
			parts := strings.Split(key, ".")
			if len(parts) > 2 && pluralCategories[parts[len(parts)-1]] {
				key = strings.Join(parts[:len(parts)-1], ".")
			}
		}
		set[key] = true
	}
	result := make([]string, 0, len(set))
	for key := range set {
		result = append(result, key)
	}
	sort.Strings(result)
	return result
}

func translationExists(code, key string) bool {
	if Translate(code, key) != key {
		return true
	}
	_, exists := lookupPlural(code, key)
	return exists
}

func flattenKeys(prefix string, value interface{}, keys *[]string) {
	object, ok := value.(map[string]interface{})
	if !ok {
		*keys = append(*keys, prefix)
		return
	}
	if strings.HasPrefix(prefix, "plurals.") {
		*keys = append(*keys, prefix)
		return
	}
	for key, child := range object {
		if prefix == "" {
			flattenKeys(key, child, keys)
		} else {
			flattenKeys(prefix+"."+key, child, keys)
		}
	}
}

func validateLocaleValues(t *testing.T, code string) {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("locales", code+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(content, &data); err != nil {
		t.Fatal(err)
	}
	base := flattenValues(data)
	englishContent, err := os.ReadFile(filepath.Join("locales", "en.json"))
	if err != nil {
		t.Fatal(err)
	}
	var english map[string]interface{}
	if err := json.Unmarshal(englishContent, &english); err != nil {
		t.Fatal(err)
	}
	baseEnglish := flattenValues(english)
	for key, value := range base {
		if strings.HasPrefix(key, "plurals.") {
			continue
		}
		if value == "" {
			t.Errorf("%s has an empty message at %s", code, key)
		}
		want := placeholderPattern.FindAllString(baseEnglish[key], -1)
		got := placeholderPattern.FindAllString(value, -1)
		sort.Strings(want)
		sort.Strings(got)
		if !reflect.DeepEqual(want, got) {
			t.Errorf("%s placeholders at %s = %v, want %v", code, key, got, want)
		}
	}
	validatePluralValues(t, code, data, english)
}

func validatePluralValues(t *testing.T, code string, data, english map[string]interface{}) {
	t.Helper()
	localMessages := pluralMessages(data)
	englishMessages := pluralMessages(english)
	allowed := make(map[string]bool)
	for _, category := range languageByCode(code).Plurals {
		allowed[category] = true
	}
	allowed["zero"] = true
	for key, message := range localMessages {
		if len(message) == 0 {
			t.Errorf("%s plural message %s has no categories", code, key)
			continue
		}
		for _, required := range languageByCode(code).Plurals {
			if _, exists := message[required]; !exists {
				t.Errorf("%s plural message %s is missing CLDR category %s", code, key, required)
			}
		}
		for category, text := range message {
			if !allowed[category] {
				t.Errorf("%s plural message %s has unsupported category %s", code, key, category)
			}
			if text == "" {
				t.Errorf("%s plural message %s.%s is empty", code, key, category)
			}
		}
		englishMessage := englishMessages[key]
		want := placeholdersExceptCount(englishMessage["other"])
		for category, text := range message {
			got := placeholdersExceptCount(text)
			sort.Strings(want)
			sort.Strings(got)
			if !reflect.DeepEqual(want, got) {
				t.Errorf("%s plural placeholders at %s.%s = %v, want %v", code, key, category, got, want)
			}
		}
	}
}

func pluralMessages(data map[string]interface{}) map[string]map[string]string {
	result := make(map[string]map[string]string)
	root, ok := data["plurals"].(map[string]interface{})
	if !ok {
		return result
	}
	var walk func(string, interface{})
	walk = func(prefix string, current interface{}) {
		object, ok := current.(map[string]interface{})
		if !ok {
			return
		}
		message := make(map[string]string, len(object))
		for category, value := range object {
			text, ok := value.(string)
			if !ok {
				message = nil
				break
			}
			message[category] = text
		}
		if message != nil {
			result["plurals."+prefix] = message
			return
		}
		for name, child := range object {
			childPrefix := name
			if prefix != "" {
				childPrefix = prefix + "." + name
			}
			walk(childPrefix, child)
		}
	}
	for name, value := range root {
		walk(name, value)
	}
	return result
}

func placeholdersExceptCount(text string) []string {
	placeholders := placeholderPattern.FindAllString(text, -1)
	result := make([]string, 0, len(placeholders))
	for _, placeholder := range placeholders {
		if placeholder != "{count}" {
			result = append(result, placeholder)
		}
	}
	return result
}

func languageByCode(code string) Language {
	for _, lang := range registry {
		if lang.Code == code {
			return lang
		}
	}
	return registry[0]
}

func flattenValues(value map[string]interface{}) map[string]string {
	values := make(map[string]string)
	var walk func(string, interface{})
	walk = func(prefix string, current interface{}) {
		switch typed := current.(type) {
		case map[string]interface{}:
			for key, child := range typed {
				if prefix == "" {
					walk(key, child)
				} else {
					walk(prefix+"."+key, child)
				}
			}
		case string:
			if !regexp.MustCompile(`^meta\.`).MatchString(prefix) {
				values[prefix] = typed
			}
		}
	}
	walk("", value)
	return values
}
