package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/securitypgp"
)

func TestPublishedSecurityPGPKeyAndDisclosure(t *testing.T) {
	useDevelopmentMode(t)
	t.Setenv("DOMAIN", "quotes.example")
	manager, err := securitypgp.New(t.TempDir(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	metadata, err := manager.Generate("Quotes Security", "security@example.test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	previous := config.Get().Web.Security.PublishPGPKey
	config.Get().Web.Security.PublishPGPKey = true
	t.Cleanup(func() { config.Get().Web.Security.PublishPGPKey = previous })

	request := httptest.NewRequest(http.MethodGet, "https://quotes.example/.well-known/pgp-key.asc", nil)
	response := httptest.NewRecorder()
	pgpPublicKeyHandler(manager)(response, request)
	if response.Code != http.StatusOK || !strings.HasPrefix(response.Header().Get("Content-Type"), "application/pgp-keys") || !strings.Contains(response.Body.String(), "BEGIN PGP PUBLIC KEY BLOCK") {
		t.Fatalf("public key response: status=%d type=%q body=%q", response.Code, response.Header().Get("Content-Type"), response.Body.String())
	}

	data := securityOverviewData(request, nil, manager)
	pgp, ok := data["pgp"].(map[string]interface{})
	if !ok || pgp["available"] != true || pgp["fingerprint"] != metadata.Fingerprint || pgp["url"] != "https://quotes.example/.well-known/pgp-key.asc" {
		t.Fatalf("security API PGP data = %#v", data["pgp"])
	}
	securityText := httptest.NewRecorder()
	securityTxtPage(nil, manager)(securityText, request)
	if !strings.Contains(securityText.Body.String(), "Encryption: https://quotes.example/.well-known/pgp-key.asc") {
		t.Fatalf("security.txt omitted published key: %s", securityText.Body.String())
	}

	config.Get().Web.Security.PublishPGPKey = false
	response = httptest.NewRecorder()
	pgpPublicKeyHandler(manager)(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled public key status=%d, want %d", response.Code, http.StatusNotFound)
	}
	entity, loadedMetadata, err := manager.LoadPrivate()
	if err != nil || entity == nil || loadedMetadata.Fingerprint != metadata.Fingerprint {
		t.Fatalf("load generated private key after publishing: metadata=%#v err=%v", loadedMetadata, err)
	}
}
