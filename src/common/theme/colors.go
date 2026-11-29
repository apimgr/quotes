package theme

import "strings"

// ThemePalette contains the shared literal web color roles.
type ThemePalette struct {
	Background string `json:"background"`
	Foreground string `json:"foreground"`
	Primary    string `json:"primary"`
	Secondary  string `json:"secondary"`
	Accent     string `json:"accent"`
	Success    string `json:"success"`
	Warning    string `json:"warning"`
	Error      string `json:"error"`
	Info       string `json:"info"`
	Surface    string `json:"surface"`
	SurfaceAlt string `json:"surface_alt"`
	Border     string `json:"border"`
	Muted      string `json:"muted"`
}

// ThemePaletteDark is the project-wide default palette.
var ThemePaletteDark = ThemePalette{
	Background: "#282a36", Foreground: "#f8f8f2",
	Primary: "#bd93f9", Secondary: "#50fa7b", Accent: "#ff79c6",
	Success: "#50fa7b", Warning: "#ffb86c", Error: "#ff5555", Info: "#8be9fd",
	Surface: "#2b2d3a", SurfaceAlt: "#21222c", Border: "#44475a", Muted: "#939fcc",
}

// ThemePaletteLight is the project-wide light palette.
var ThemePaletteLight = ThemePalette{
	Background: "#ffffff", Foreground: "#1f2328",
	Primary: "#0969da", Secondary: "#1a7f37", Accent: "#8250df",
	Success: "#1a7f37", Warning: "#9a6700", Error: "#d1242f", Info: "#0969da",
	Surface: "#f6f8fa", SurfaceAlt: "#eff2f5", Border: "#d1d9e0", Muted: "#59636e",
}

// CSSVariables emits the shared palette tokens for the server-rendered theme
// classes. Auto mode follows the operating system without JavaScript.
func CSSVariables() string {
	var css strings.Builder
	css.WriteString(".theme-dark{")
	writePalette(&css, ThemePaletteDark)
	css.WriteString("}\n.theme-light{")
	writePalette(&css, ThemePaletteLight)
	css.WriteString("}\n.theme-auto{")
	writePalette(&css, ThemePaletteDark)
	css.WriteString("}\n@media(prefers-color-scheme:light){.theme-auto{")
	writePalette(&css, ThemePaletteLight)
	css.WriteString("}}\n")
	return css.String()
}

func writePalette(css *strings.Builder, palette ThemePalette) {
	values := [][2]string{
		{"--color-bg", palette.Background}, {"--color-bg-secondary", palette.SurfaceAlt},
		{"--color-bg-card", palette.Surface}, {"--color-text", palette.Foreground},
		{"--color-muted", palette.Muted}, {"--color-border", palette.Border},
		{"--color-success", palette.Success}, {"--color-error", palette.Error},
		{"--color-warning", palette.Warning}, {"--color-info", palette.Info},
		{"--color-primary", palette.Primary}, {"--color-secondary", palette.Secondary},
		{"--color-accent", palette.Accent},
		{"--theme-background", palette.Background}, {"--theme-foreground", palette.Foreground},
		{"--theme-primary", palette.Primary}, {"--theme-secondary", palette.Secondary},
		{"--theme-accent", palette.Accent}, {"--theme-success", palette.Success},
		{"--theme-warning", palette.Warning}, {"--theme-error", palette.Error},
		{"--theme-info", palette.Info}, {"--theme-surface", palette.Surface},
		{"--theme-surface-alt", palette.SurfaceAlt}, {"--theme-border", palette.Border},
		{"--theme-muted", palette.Muted}, {"--bg", palette.Background},
		{"--panel", palette.Surface}, {"--text", palette.Foreground},
		{"--muted", palette.Muted}, {"--accent", palette.Primary},
	}
	for index, entry := range values {
		if index != 0 {
			css.WriteByte(';')
		}
		css.WriteString(entry[0])
		css.WriteByte(':')
		css.WriteString(entry[1])
	}
}
