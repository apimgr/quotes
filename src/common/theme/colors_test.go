package theme

import (
	"strings"
	"testing"
)

func TestCSSVariablesExposeDarkLightAndAutoTokens(t *testing.T) {
	css := CSSVariables()
	for _, want := range []string{
		".theme-dark{--color-bg:#282a36",
		".theme-light{--color-bg:#ffffff",
		".theme-auto{--color-bg:#282a36",
		"@media(prefers-color-scheme:light){.theme-auto{",
		"--theme-info:#0969da",
		"--theme-muted:#59636e",
		"--color-primary:#0969da",
		"--color-success:#1a7f37",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("theme CSS does not contain %q", want)
		}
	}
	for _, excluded := range []string{
		"--color-bg-hover:", "--color-bg-active:", "--color-code-bg:",
		"--color-success-bg:", "--color-border-hover:", "--color-on-error:",
	} {
		if strings.Contains(css, excluded) {
			t.Errorf("page-only CSS role %q must not be a ThemePalette field", excluded)
		}
	}
}
