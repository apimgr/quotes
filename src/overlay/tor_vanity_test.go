package overlay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/apimgr/quotes/src/config"
)

func TestTorKeyFilesUseTorExpandedSecretFormat(t *testing.T) {
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	address, secret, public, err := torKeyFiles(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[a-z2-7]{56}\.onion$`).MatchString(address) {
		t.Fatalf("invalid v3 onion address: %q", address)
	}
	if len(secret) != len(torSecretKeyHeader)+64 || string(secret[:len(torSecretKeyHeader)]) != torSecretKeyHeader {
		t.Fatalf("unexpected Tor secret key file format: length=%d", len(secret))
	}
	if len(public) != len(torPublicKeyHeader)+ed25519.PublicKeySize || string(public[:len(torPublicKeyHeader)]) != torPublicKeyHeader {
		t.Fatalf("unexpected Tor public key file format: length=%d", len(public))
	}
	if got := addressForPublic(public[len(torPublicKeyHeader):]); got != address {
		t.Fatalf("public key address = %q, want %q", got, address)
	}
}

func TestTorVanityCandidatesArePrivateAndDiscoverable(t *testing.T) {
	manager := NewTorManager(context.TODO(), config.TorConfig{})
	manager.dirs.Data = t.TempDir()
	_, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	address, secret, public, err := torKeyFiles(privateKey)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.storeVanityCandidate(address, secret, public); err != nil {
		t.Fatal(err)
	}
	candidates := manager.VanityCandidates()
	if len(candidates) != 1 || candidates[0] != address {
		t.Fatalf("candidates = %v, want %q", candidates, address)
	}
	directory := filepath.Join(manager.dirs.Data, "tor", "vanity", strings.TrimSuffix(address, ".onion"))
	for _, name := range []string{"hs_ed25519_secret_key", "hs_ed25519_public_key", "hostname"} {
		info, err := os.Stat(filepath.Join(directory, name))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0600 {
			t.Errorf("%s permissions = %04o, want 0600", name, info.Mode().Perm())
		}
	}
	info, err := os.Stat(filepath.Dir(directory))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0700 {
		t.Errorf("vanity root permissions = %04o, want 0700", info.Mode().Perm())
	}
}

func TestStartVanityRejectsInvalidPrefixAndWorkerCount(t *testing.T) {
	manager := NewTorManager(context.TODO(), config.TorConfig{})
	manager.dirs.Data = t.TempDir()
	for _, test := range []struct {
		name    string
		prefix  string
		workers int
	}{
		{name: "empty prefix"},
		{name: "uppercase prefix", prefix: "ABC"},
		{name: "invalid base32", prefix: "a1"},
		{name: "too long", prefix: "abcdefg"},
		{name: "negative workers", prefix: "a", workers: -1},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := manager.StartVanity(test.prefix, test.workers); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}
