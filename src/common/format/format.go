// Package format provides locale-aware presentation for common numeric values.
package format

import (
	"math"
	"time"

	"github.com/apimgr/quotes/src/common/i18n"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Count formats an integer with the locale's grouping separators.
func Count(value int64, lang string) string {
	return printer(lang).Sprintf("%d", value)
}

// Duration formats a duration using its largest units and at most two units.
func Duration(value time.Duration, lang string) string {
	seconds := int64(value / time.Second)
	negative := seconds < 0
	if negative {
		seconds = -seconds
	}
	var result string
	switch {
	case seconds < 60:
		result = durationUnit(lang, "seconds", seconds)
	case seconds < 3600:
		result = joinDuration(lang,
			durationUnit(lang, "minutes", seconds/60),
			"seconds",
			seconds%60,
		)
	case seconds < 86400:
		result = joinDuration(lang,
			durationUnit(lang, "hours", seconds/3600),
			"minutes",
			(seconds%3600)/60,
		)
	default:
		result = joinDuration(lang,
			durationUnit(lang, "days", seconds/86400),
			"hours",
			(seconds%86400)/3600,
		)
	}
	if negative {
		return "−" + result
	}
	return result
}

// Size formats a byte count using 1024-based units and at most one decimal.
func Size(value int64, lang string) string {
	negative := value < 0
	magnitude := uint64(value)
	if negative {
		magnitude = uint64(-(value + 1)) + 1
	}
	units := []string{"bytes", "kilobytes", "megabytes", "gigabytes", "terabytes"}
	amount := float64(magnitude)
	unit := 0
	for amount >= 1024 && unit < len(units)-1 {
		amount /= 1024
		unit++
	}
	shown := math.Round(amount*10) / 10
	display := printer(lang).Sprintf("%.1f", amount)
	var result string
	if shown == math.Trunc(shown) {
		display = printer(lang).Sprintf("%.0f", shown)
		result = i18n.TranslatePluralFormatted(lang, "plurals.size."+units[unit], int(shown), display)
	} else {
		result = i18n.TranslatePluralOtherFormatted(lang, "plurals.size."+units[unit], display)
	}
	if negative {
		return "−" + result
	}
	return result
}

func durationUnit(lang, unit string, count int64) string {
	display := Count(count, lang)
	return i18n.TranslatePluralFormatted(lang, "plurals.duration."+unit, int(count), display)
}

func joinDuration(lang string, first, secondUnit string, second int64) string {
	if second == 0 {
		return first
	}
	return first + " " + durationUnit(lang, secondUnit, second)
}

func printer(lang string) *message.Printer {
	code := i18n.Normalize(lang)
	if code == "" {
		code = "en"
	}
	tag, err := language.Parse(code)
	if err != nil {
		tag = language.English
	}
	return message.NewPrinter(tag)
}
