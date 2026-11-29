package securitypgp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRotationStagesReencryptsAndPromotesReports(t *testing.T) {
	directory := t.TempDir()
	manager, err := New(directory, bytes.Repeat([]byte{0x51}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	oldMetadata, err := manager.Generate("Quotes Security", "security@example.test", now.Add(-time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	plaintext := []byte("retained security report")
	oldCiphertext, err := manager.EncryptReport(plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	newMetadata, err := manager.PrepareRotation("Quotes Security", "security@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	if newMetadata.Fingerprint == oldMetadata.Fingerprint {
		t.Fatal("rotation reused the active fingerprint")
	}
	stagedCiphertext, err := manager.EncryptStagedReport(plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.DecryptReport(stagedCiphertext); err == nil {
		t.Fatal("staged report decrypted before staged private key promotion")
	}
	if err := manager.RecoverRotation("not-the-committed-fingerprint"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(directory, stagedPublicFilename)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("uncommitted staged public key still exists: %v", err)
	}
	newMetadata, err = manager.PrepareRotation("Quotes Security", "security@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	stagedCiphertext, err = manager.EncryptStagedReport(plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.RecoverRotation(newMetadata.Fingerprint); err != nil {
		t.Fatal(err)
	}
	current, _, err := manager.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	currentMetadata, err := ValidatePublicKey(current, now)
	if err != nil || currentMetadata.Fingerprint != newMetadata.Fingerprint {
		t.Fatalf("recovered fingerprint = %q, want %q (err=%v)", currentMetadata.Fingerprint, newMetadata.Fingerprint, err)
	}
	decrypted, err := manager.DecryptReport(stagedCiphertext)
	if err != nil || !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("rotated report = %q, %v", decrypted, err)
	}
	if _, err := manager.DecryptReport(oldCiphertext); err == nil {
		t.Fatal("old report unexpectedly decrypts with the replacement key")
	}
	if info, err := os.Stat(filepath.Join(directory, retiredPrivateFilename)); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("retained private key permissions = %v, %v", info, err)
	}
}

func TestRotationRecoveryCompletesCleanupAfterPromotion(t *testing.T) {
	directory := t.TempDir()
	manager, err := New(directory, bytes.Repeat([]byte{0x61}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	now := time.Now().UTC().Truncate(time.Second)
	if _, err := manager.Generate("Quotes Security", "security@example.test", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	metadata, err := manager.PrepareRotation("Quotes Security", "security@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.retainActivePrivate(); err != nil {
		t.Fatal(err)
	}
	activePublic, activePrivate := manager.paths()
	stagedPublic, stagedPrivate := manager.stagedPaths()
	if err := replaceFromFile(stagedPrivate, activePrivate); err != nil {
		t.Fatal(err)
	}
	if err := replaceFromFile(stagedPublic, activePublic); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(stagedPrivate); err != nil {
		t.Fatal(err)
	}
	if err := manager.RecoverRotation(metadata.Fingerprint); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(stagedPublic); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged public file remains after completed promotion recovery: %v", err)
	}
	if _, _, err := manager.LoadPrivate(); err != nil {
		t.Fatalf("promoted private key did not load after recovery: %v", err)
	}
}
