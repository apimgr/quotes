package i18n

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
	_ "time/tzdata"

	"golang.org/x/text/feature/plural"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

//go:embed locales/*.json
var locales embed.FS

type Language struct {
	Code       string
	Name       string
	NativeName string
	Direction  string
	Plurals    []string
}

var registry = []Language{
	{Code: "en", Name: "English", NativeName: "English", Direction: "ltr", Plurals: []string{"one", "other"}},
	{Code: "es", Name: "Spanish", NativeName: "Español", Direction: "ltr", Plurals: []string{"one", "other"}},
	{Code: "fr", Name: "French", NativeName: "Français", Direction: "ltr", Plurals: []string{"one", "other"}},
	{Code: "ar", Name: "Arabic", NativeName: "العربية", Direction: "rtl", Plurals: []string{"zero", "one", "two", "few", "many", "other"}},
	{Code: "de", Name: "German", NativeName: "Deutsch", Direction: "ltr", Plurals: []string{"one", "other"}},
	{Code: "it", Name: "Italian", NativeName: "Italiano", Direction: "ltr", Plurals: []string{"one", "many", "other"}},
}

var messages map[string]map[string]interface{}

func init() {
	messages = make(map[string]map[string]interface{}, len(registry))
	for _, lang := range registry {
		content, err := fs.ReadFile(locales, "locales/"+lang.Code+".json")
		if err != nil {
			panic(fmt.Sprintf("read embedded %s locale: %v", lang.Code, err))
		}
		var data map[string]interface{}
		if err := json.Unmarshal(content, &data); err != nil {
			panic(fmt.Sprintf("parse embedded %s locale: %v", lang.Code, err))
		}
		messages[lang.Code] = data
	}
}

func Languages() []Language { return append([]Language(nil), registry...) }

func IsSupported(code string) bool { _, ok := lookup(code); return ok }

func Normalize(code string) string {
	if lang, ok := lookup(code); ok {
		return lang.Code
	}
	parsed, err := language.Parse(strings.TrimSpace(code))
	if err == nil {
		base, _ := parsed.Base()
		if lang, ok := lookup(base.String()); ok {
			return lang.Code
		}
	}
	return ""
}

func Resolve(query, cookie, acceptLanguage string) string {
	if lang := Normalize(query); lang != "" {
		return lang
	}
	if lang := Normalize(cookie); lang != "" {
		return lang
	}
	tags, _, err := language.ParseAcceptLanguage(acceptLanguage)
	if err == nil {
		for _, tag := range tags {
			if lang := Normalize(tag.String()); lang != "" {
				return lang
			}
		}
	}
	return "en"
}

// ResolveAvailable applies normal preference priority while restricting choices
// to the languages enabled by the server configuration.
func ResolveAvailable(query, cookie, acceptLanguage, defaultLanguage string, available []string) string {
	allowed := make(map[string]struct{}, len(available))
	for _, code := range available {
		if normalized := Normalize(code); normalized != "" {
			allowed[normalized] = struct{}{}
		}
	}
	if defaultLanguage = Normalize(defaultLanguage); defaultLanguage == "" {
		defaultLanguage = "en"
	}
	if _, ok := allowed[defaultLanguage]; !ok {
		defaultLanguage = "en"
	}
	resolve := func(value string) string {
		code := Normalize(value)
		if _, ok := allowed[code]; ok {
			return code
		}
		return ""
	}
	if strings.TrimSpace(query) != "" {
		if code := resolve(query); code != "" {
			return code
		}
		return "en"
	}
	if code := resolve(cookie); code != "" {
		return code
	}
	tags, _, err := language.ParseAcceptLanguage(acceptLanguage)
	if err == nil {
		for _, tag := range tags {
			if code := resolve(tag.String()); code != "" {
				return code
			}
		}
	}
	if strings.TrimSpace(acceptLanguage) != "" {
		return "en"
	}
	return defaultLanguage
}

func Direction(code string) string {
	if lang, ok := lookup(code); ok {
		return lang.Direction
	}
	return "ltr"
}

func Translate(code, key string) string {
	if value, ok := lookupMessage(code, key); ok {
		return value
	}
	if value, ok := lookupMessage("en", key); ok {
		return value
	}
	return key
}

func Format(code, key string, values map[string]string) string {
	text := Translate(code, key)
	for name, value := range values {
		text = strings.ReplaceAll(text, "{"+name+"}", value)
	}
	return text
}

// FormatTime formats a timestamp in UTC for Tor requests and in the configured
// server timezone for other requests.
func FormatTime(r *http.Request, value time.Time, lang string) string {
	if r != nil {
		host := r.Host
		if requestHost, _, err := net.SplitHostPort(host); err == nil {
			host = requestHost
		}
		if strings.HasSuffix(strings.ToLower(host), ".onion") {
			return FormatTimeInZone(value, lang, "UTC")
		}
	}
	zone := strings.TrimSpace(os.Getenv("TZ"))
	if zone == "" {
		zone = "America/New_York"
	}
	return FormatTimeInZone(value, lang, zone)
}

// FormatTimeInZone formats a timestamp with a locale layout and an explicit
// IANA timezone. Invalid zones fall back to UTC, never the host's local zone.
func FormatTimeInZone(value time.Time, lang, zone string) string {
	location, err := time.LoadLocation(zone)
	if err != nil {
		location = time.UTC
	}
	formatted := value.In(location).Format(Translate(lang, "format.datetime"))
	if am := Translate(lang, "format.am"); am != "format.am" {
		formatted = strings.ReplaceAll(formatted, "AM", am)
	}
	if pm := Translate(lang, "format.pm"); pm != "format.pm" {
		formatted = strings.ReplaceAll(formatted, "PM", pm)
	}
	if digits := Translate(lang, "format.digits"); digits != "format.digits" {
		formatted = localizeDigits(formatted, digits)
	}
	return formatted
}

func localizeDigits(value, digits string) string {
	localized := []rune(digits)
	if len(localized) != 10 {
		return value
	}
	var result strings.Builder
	result.Grow(len(value))
	for _, character := range value {
		if character >= '0' && character <= '9' {
			result.WriteRune(localized[character-'0'])
		} else {
			result.WriteRune(character)
		}
	}
	return result.String()
}

func TranslateFormat(code, key string, values map[string]string) string {
	return Format(code, key, values)
}

func TranslatePlural(code, key string, count int) string {
	code = Normalize(code)
	if code == "" {
		code = "en"
	}
	if message, ok := lookupPlural(code, key); ok {
		if count == 0 {
			if value, exists := message["zero"]; exists {
				return formatPlural(code, value, count)
			}
		}
		tag, err := language.Parse(code)
		if err == nil {
			form := plural.Cardinal.MatchPlural(tag, count, 0, 0, 0, 0)
			if category, exists := pluralKeys[form]; exists {
				if _, found := message[category]; found {
					return formatPlural(code, message[category], count)
				}
			}
		}
		if value, exists := message["other"]; exists {
			return formatPlural(code, value, count)
		}
	}
	if code != "en" {
		if message, ok := lookupPlural("en", key); ok {
			if count == 0 {
				if value, exists := message["zero"]; exists {
					return formatPlural("en", value, count)
				}
			}
			if tag, err := language.Parse("en"); err == nil {
				form := plural.Cardinal.MatchPlural(tag, count, 0, 0, 0, 0)
				if category, exists := pluralKeys[form]; exists {
					if value, found := message[category]; found {
						return formatPlural("en", value, count)
					}
				}
				if value, exists := message["other"]; exists {
					return formatPlural("en", value, count)
				}
			}
		}
	}
	return key
}

func TranslatePluralFormatted(code, key string, count int, display string) string {
	code = Normalize(code)
	if code == "" {
		code = "en"
	}
	if value := pluralMessage(code, key, count); value != "" {
		return strings.ReplaceAll(value, "{count}", display)
	}
	if value := pluralMessage("en", key, count); value != "" {
		return strings.ReplaceAll(value, "{count}", display)
	}
	return key
}

func TranslatePluralOtherFormatted(code, key, display string) string {
	code = Normalize(code)
	if code == "" {
		code = "en"
	}
	if message, ok := lookupPlural(code, key); ok {
		if value, exists := message["other"]; exists {
			return strings.ReplaceAll(value, "{count}", display)
		}
	}
	if message, ok := lookupPlural("en", key); ok {
		if value, exists := message["other"]; exists {
			return strings.ReplaceAll(value, "{count}", display)
		}
	}
	return key
}

func pluralMessage(code, key string, count int) string {
	message, ok := lookupPlural(code, key)
	if !ok {
		return ""
	}
	if count == 0 {
		if value, exists := message["zero"]; exists {
			return value
		}
	}
	tag, err := language.Parse(code)
	if err == nil {
		form := plural.Cardinal.MatchPlural(tag, count, 0, 0, 0, 0)
		if category, exists := pluralKeys[form]; exists {
			if value, found := message[category]; found {
				return value
			}
		}
	}
	return message["other"]
}

func formatPlural(code, value string, count int) string {
	tag, err := language.Parse(code)
	if err != nil {
		tag = language.English
	}
	formatted := message.NewPrinter(tag).Sprintf("%d", count)
	return strings.ReplaceAll(value, "{count}", formatted)
}

var pluralKeys = map[plural.Form]string{
	plural.Zero: "zero", plural.One: "one", plural.Two: "two",
	plural.Few: "few", plural.Many: "many", plural.Other: "other",
}

func LocaleJSON(code string) ([]byte, bool) {
	lang, ok := lookup(code)
	if !ok {
		return nil, false
	}
	content, err := fs.ReadFile(locales, "locales/"+lang.Code+".json")
	return content, err == nil
}

func lookup(code string) (Language, bool) {
	code = strings.ToLower(strings.TrimSpace(code))
	for _, lang := range registry {
		if lang.Code == code {
			return lang, true
		}
	}
	return Language{}, false
}

func lookupMessage(code, key string) (string, bool) {
	lang, ok := lookup(code)
	if !ok {
		return "", false
	}
	var current interface{} = messages[lang.Code]
	for _, part := range strings.Split(key, ".") {
		object, ok := current.(map[string]interface{})
		if !ok {
			return "", false
		}
		current, ok = object[part]
		if !ok {
			return "", false
		}
	}
	value, ok := current.(string)
	return value, ok && value != ""
}

func lookupPlural(code, key string) (map[string]string, bool) {
	lang, ok := lookup(code)
	if !ok {
		return nil, false
	}
	var current interface{} = messages[lang.Code]
	for _, part := range strings.Split(key, ".") {
		object, ok := current.(map[string]interface{})
		if !ok {
			return nil, false
		}
		current, ok = object[part]
		if !ok {
			return nil, false
		}
	}
	object, ok := current.(map[string]interface{})
	if !ok {
		return nil, false
	}
	result := make(map[string]string, len(object))
	for category, value := range object {
		text, ok := value.(string)
		if !ok {
			return nil, false
		}
		result[category] = text
	}
	return result, true
}
