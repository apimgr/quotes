package securitypgp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestInstallationSecretRotationStagesAndPromotesPrivateKey(t *testing.T) {
	directory := t.TempDir()
	oldSecret, newSecret := make([]byte, 32), make([]byte, 32)
	for index := range oldSecret {
		oldSecret[index] = byte(index + 1)
		newSecret[index] = byte(index + 41)
	}
	oldManager, err := New(directory, oldSecret)
	if err != nil {
		t.Fatal(err)
	}
	defer oldManager.Close()
	if _, err := oldManager.Generate("Quotes", "security@example.test", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	if err := oldManager.StagePrivateKeyReencryption(newSecret); err != nil {
		t.Fatal(err)
	}
	if _, _, err := oldManager.LoadPrivate(); err != nil {
		t.Fatalf("active old key changed before promotion: %v", err)
	}
	if err := oldManager.PromotePrivateKeyReencryption(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := oldManager.LoadPrivate(); err == nil {
		t.Fatal("old installation secret decrypted promoted private key")
	}
	newManager, err := New(directory, newSecret)
	if err != nil {
		t.Fatal(err)
	}
	defer newManager.Close()
	if _, _, err := newManager.LoadPrivate(); err != nil {
		t.Fatalf("new installation secret did not decrypt private key: %v", err)
	}
	if err := newManager.RecoverPrivateKeyReencryption(); err != nil && !errors.Is(err, ErrNoKey) {
		t.Fatal(err)
	}
}

func TestReencryptPrivateKeyAndRetireOldKey(t *testing.T) {
	directory := t.TempDir()
	oldSecret := bytes.Repeat([]byte{0x71}, 32)
	nextSecret := bytes.Repeat([]byte{0x72}, 32)
	manager, err := New(directory, oldSecret)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	if _, err := manager.Generate("Quotes Security", "security@example.test", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := manager.ReencryptPrivateKey(nextSecret); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.LoadPrivate(); err == nil {
		t.Fatal("old secret decrypted the re-encrypted private key")
	}
	rotated, err := New(directory, nextSecret)
	if err != nil {
		t.Fatal(err)
	}
	defer rotated.Close()
	if _, _, err := rotated.LoadPrivate(); err != nil {
		t.Fatal(err)
	}
	metadata, err := rotated.PrepareRotation("Quotes Security", "security@example.test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := rotated.RecoverRotation(metadata.Fingerprint); err != nil {
		t.Fatal(err)
	}
	retained := filepath.Join(directory, retiredPrivateFilename)
	if _, err := os.Stat(retained); err != nil {
		t.Fatalf("retired private key was not retained: %v", err)
	}
	if err := rotated.RetireOldPrivate(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(retained); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("retired private key remains: %v", err)
	}
	if err := (*Manager)(nil).RetireOldPrivate(); err == nil {
		t.Fatal("nil manager retired a private key")
	}
}
