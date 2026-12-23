package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/config"
)

func TestLLMSAliasesHonorConfigurationAndSanitizeSections(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	previous := config.Get().Web.LLMS
	config.Get().Web.LLMS = config.LLMSConfig{
		IncludeEndpoints: false,
		IncludeSchemas:   true,
		CustomSections: []config.LLMSCustomSection{{
			Title:   "Additional details",
			Content: "Safe [documentation](https://example.test/docs) unsafe [link](javascript:alert(1)) <script>alert(1)</script>",
		}},
	}
	t.Cleanup(func() { config.Get().Web.LLMS = previous })

	var bodies []string
	for _, path := range []string{"/.well-known/llms.txt", "/llms.txt"} {
		response := httptest.NewRecorder()
		request := httptest.NewRequest(http.MethodGet, "https://quotes.example"+path, nil)
		llmsHandler(nil, "v1")(response, request)
		if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
			t.Fatalf("%s response: status=%d content-type=%q body=%s", path, response.Code, response.Header().Get("Content-Type"), response.Body.String())
		}
		bodies = append(bodies, response.Body.String())
	}
	if bodies[0] != bodies[1] {
		t.Fatal("llms aliases did not serve the same generated content")
	}
	body := bodies[0]
	if strings.Contains(body, "GET /api/v1/quotes -") {
		t.Error("disabled endpoint listing was still emitted")
	}
	if !strings.Contains(body, "## Schemas") || !strings.Contains(body, "Quote object.") {
		t.Error("enabled schema summary was omitted")
	}
	if !strings.Contains(body, "[documentation](https://example.test/docs)") || strings.Contains(body, "javascript:") || !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("custom Markdown was not constrained safely: %s", body)
	}
}
