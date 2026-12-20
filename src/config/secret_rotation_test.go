package config

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStageEncryptionKeyRotationReencryptsSecretsAndPromotesAtomically(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "secrets.yml")
	current := make([]byte, 32)
	next := make([]byte, 32)
	for index := range current {
		current[index] = byte(index + 1)
		next[index] = byte(index + 33)
	}
	secret, err := EncryptSecretValue("dns-provider-secret", current)
	if err != nil {
		t.Fatal(err)
	}
	document := map[string]interface{}{"server": map[string]interface{}{"security": map[string]interface{}{"encryption_key": base64.StdEncoding.EncodeToString(current)}, "ssl": map[string]interface{}{"letsencrypt": map[string]interface{}{"dns_credentials": map[string]interface{}{"CF_DNS_API_TOKEN": secret}}}}}
	if err := writeMergedSecrets(path, document); err != nil {
		t.Fatal(err)
	}
	if err := StageEncryptionKeyRotation(path, current, next); err != nil {
		t.Fatal(err)
	}
	activeKey, err := ReadEncryptionKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(activeKey) != string(current) {
		t.Fatal("staging changed the active key")
	}
	staged := path + ".new"
	info, err := os.Stat(staged)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("staged mode = %o, want 0600", info.Mode().Perm())
	}
	stagedDocument, err := readYAMLMapIfExists(staged)
	if err != nil {
		t.Fatal(err)
	}
	stagedContents, err := os.ReadFile(staged)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(stagedContents), "security:\n") || !strings.Contains(string(stagedContents), "\nssl:\n") || strings.Contains(string(stagedContents), "\nserver:\n") {
		t.Fatalf("staged secrets do not use canonical flat sections:\n%s", stagedContents)
	}
	rotatedValue := getYAMLPathValue(stagedDocument, []string{"server", "ssl", "letsencrypt", "dns_credentials", "CF_DNS_API_TOKEN"})
	rotated, ok := rotatedValue.(string)
	if !ok {
		t.Fatalf("rotated credential has type %T", rotatedValue)
	}
	plain, err := DecryptSecretValue(rotated, next)
	if err != nil || plain != "dns-provider-secret" {
		t.Fatalf("rotated credential = %q, %v", plain, err)
	}
	if err := InstallStagedEncryptionKey(path); err != nil {
		t.Fatal(err)
	}
	activeKey, err = ReadEncryptionKey(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(activeKey) != string(next) {
		t.Fatal("staged key was not promoted")
	}
}
