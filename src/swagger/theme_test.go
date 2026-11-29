package swagger

import (
	"strings"
	"testing"
)

func TestCSSUsesSharedThemeTokens(t *testing.T) {
	css := CSS()
	for _, want := range []string{
		`[id="swagger-ui"]{inline-size:100%;min-inline-size:0;min-block-size:60dvh;max-inline-size:100%;overflow-x:auto;color:var(--theme-foreground);background:var(--theme-background)}`,
		".swagger-ui .topbar{display:none}",
		"background:var(--theme-surface)",
		"color:var(--theme-primary)",
		".swagger-ui .json-schema-2020-12-head{background:var(--theme-background)}",
		".swagger-ui button,.swagger-ui .btn,.swagger-ui input,.swagger-ui select,.swagger-ui textarea{min-block-size:44px;min-inline-size:44px}",
	} {
		if !strings.Contains(css, want) {
			t.Errorf("Swagger CSS does not contain %q", want)
		}
	}
}
