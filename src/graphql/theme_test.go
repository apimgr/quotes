package graphql

import (
	"strings"
	"testing"
)

func TestCSSUsesDarkAndLightPaletteChannels(t *testing.T) {
	css := CSS()
	for _, want := range []string{
		`[id="graphiql"] {`,
		"@media (prefers-color-scheme: light)",
		".theme-light [id=\"graphiql\"]",
		"--color-base: 231, 15%, 18%",
		"block-size: 100%",
		"contain: inline-size; overflow-x: auto;",
		`#graphiql button,#graphiql [role="button"] { min-inline-size: 44px; min-block-size: 44px; }`,
		`#graphiql [style*="left: -1000px"] { display: none !important; }`,
		"@media (max-width: 480px) { .graphiql-logo { display: none; } }",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("GraphiQL CSS does not contain %q", want)
		}
	}
}

func TestHSLColorConversion(t *testing.T) {
	for _, test := range []struct {
		color string
		want  string
	}{
		{"#000000", "0, 0%, 0%"},
		{"#ffffff", "0, 0%, 100%"},
		{"#ff0000", "0, 100%, 50%"},
		{"#00ff00", "120, 100%, 50%"},
		{"#0000ff", "240, 100%, 50%"},
		{"#ff00ff", "300, 100%, 50%"},
		{"xyz", "0, 0%, 0%"},
	} {
		if got := hsl(test.color); got != test.want {
			t.Errorf("hsl(%q) = %q, want %q", test.color, got, test.want)
		}
	}
}
