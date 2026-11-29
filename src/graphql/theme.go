package graphql

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/apimgr/quotes/src/common/theme"
)

// CSS returns GraphiQL overrides and HSL-channel variables derived from the
// shared literal palette. GraphiQL consumes these colors as hsl() channels.
func CSS() string {
	return `@import url("/static/vendor/graphiql/graphiql.min.css") layer(reset);
@layer pages {
` + fmt.Sprintf(`[id="graphiql"] {
  --color-base: %s;
  --color-neutral: %s;
  --color-primary: %s;
  --color-secondary: %s;
  --color-tertiary: %s;
  --color-info: %s;
  --color-success: %s;
  --color-warning: %s;
  --color-error: %s;
  --alpha-background-light: .12;
  --alpha-background-medium: .22;
  --alpha-background-heavy: .38;
  background: var(--theme-background);
  color: var(--theme-foreground);
}
@media (prefers-color-scheme: light) {
  .theme-auto [id="graphiql"] {
    --color-base: %s;
    --color-neutral: %s;
    --color-primary: %s;
    --color-secondary: %s;
    --color-tertiary: %s;
    --color-info: %s;
    --color-success: %s;
    --color-warning: %s;
    --color-error: %s;
  }
}
.theme-light [id="graphiql"] {
  --color-base: %s;
  --color-neutral: %s;
  --color-primary: %s;
  --color-secondary: %s;
  --color-tertiary: %s;
  --color-info: %s;
  --color-success: %s;
  --color-warning: %s;
  --color-error: %s;
}
.graphiql-container { direction: ltr; inline-size: 100%%; min-inline-size: 0; max-inline-size: 100%%; block-size: 100%%; contain: inline-size; overflow-x: auto; }
.graphiql-session-header { flex-wrap: wrap; }
.graphiql-session-header-right { min-inline-size: 0; max-inline-size: 100%%; overflow-wrap: anywhere; }
.graphiql-main,.graphiql-sessions,.graphiql-session,.graphiql-editors,.graphiql-query-editor,.graphiql-response,.graphiql-plugin,.CodeMirror { inline-size: 100%%; min-inline-size: 0; max-inline-size: 100%%; }
.CodeMirror-scroll { inline-size: 100%%; min-inline-size: 0; max-inline-size: 100%%; }
#graphiql button,#graphiql [role="button"] { min-inline-size: 44px; min-block-size: 44px; }
.graphiql-editor.hidden { display: none; }
#graphiql [style*="left: -1000px"] { display: none !important; }
@media (max-width: 480px) { .graphiql-logo { display: none; } }
`, hsl(theme.ThemePaletteDark.Background), hsl(theme.ThemePaletteDark.Foreground), hsl(theme.ThemePaletteDark.Primary), hsl(theme.ThemePaletteDark.Secondary), hsl(theme.ThemePaletteDark.Accent), hsl(theme.ThemePaletteDark.Info), hsl(theme.ThemePaletteDark.Success), hsl(theme.ThemePaletteDark.Warning), hsl(theme.ThemePaletteDark.Error), hsl(theme.ThemePaletteLight.Background), hsl(theme.ThemePaletteLight.Foreground), hsl(theme.ThemePaletteLight.Primary), hsl(theme.ThemePaletteLight.Secondary), hsl(theme.ThemePaletteLight.Accent), hsl(theme.ThemePaletteLight.Info), hsl(theme.ThemePaletteLight.Success), hsl(theme.ThemePaletteLight.Warning), hsl(theme.ThemePaletteLight.Error), hsl(theme.ThemePaletteLight.Background), hsl(theme.ThemePaletteLight.Foreground), hsl(theme.ThemePaletteLight.Primary), hsl(theme.ThemePaletteLight.Secondary), hsl(theme.ThemePaletteLight.Accent), hsl(theme.ThemePaletteLight.Info), hsl(theme.ThemePaletteLight.Success), hsl(theme.ThemePaletteLight.Warning), hsl(theme.ThemePaletteLight.Error)) + "\n}"
}

func hsl(color string) string {
	color = strings.TrimPrefix(color, "#")
	if len(color) != 6 {
		return "0, 0%, 0%"
	}
	red, errRed := strconv.ParseUint(color[0:2], 16, 8)
	green, errGreen := strconv.ParseUint(color[2:4], 16, 8)
	blue, errBlue := strconv.ParseUint(color[4:6], 16, 8)
	if errRed != nil || errGreen != nil || errBlue != nil {
		return "0, 0%, 0%"
	}
	r, g, b := float64(red)/255, float64(green)/255, float64(blue)/255
	maximum, minimum := max(r, g, b), min(r, g, b)
	hue, saturation, lightness := 0.0, 0.0, (maximum+minimum)/2
	if maximum != minimum {
		delta := maximum - minimum
		if lightness > .5 {
			saturation = delta / (2 - maximum - minimum)
		} else {
			saturation = delta / (maximum + minimum)
		}
		switch maximum {
		case r:
			hue = (g-b)/delta + 6*float64(boolInt(g < b))
		case g:
			hue = (b-r)/delta + 2
		default:
			hue = (r-g)/delta + 4
		}
		hue *= 60
	}
	return fmt.Sprintf("%.0f, %.0f%%, %.0f%%", hue, saturation*100, lightness*100)
}

func boolInt(value bool) int {
	if value {
		return 1
	}
	return 0
}
