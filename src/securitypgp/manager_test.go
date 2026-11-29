package securitypgp

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGenerateExportLoadAndDelete(t *testing.T) {
	directory := t.TempDir()
	secret := bytes.Repeat([]byte{0x41}, 32)
	manager, err := New(directory, secret)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	metadata, err := manager.Generate("Quotes", "security@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(metadata.Fingerprint) != 40 || metadata.Fingerprint != strings.ToUpper(metadata.Fingerprint) {
		t.Fatalf("fingerprint = %q, want 40 uppercase hex characters", metadata.Fingerprint)
	}
	if !metadata.CreatedAt.Equal(now) || !metadata.ExpiresAt.Equal(now.AddDate(2, 0, 0)) {
		t.Fatalf("key validity = %s through %s, want %s through %s", metadata.CreatedAt, metadata.ExpiresAt, now, now.AddDate(2, 0, 0))
	}
	public, publicMetadata, err := manager.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(public, []byte("BEGIN PGP PUBLIC KEY BLOCK")) || publicMetadata.Fingerprint != metadata.Fingerprint {
		t.Fatalf("public key or fingerprint does not match generated metadata: %q %+v", public, publicMetadata)
	}
	privatePath := filepath.Join(directory, privateFilename)
	privateFile, err := os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(privateFile, []byte("BEGIN PGP PRIVATE KEY BLOCK")) || string(privateFile[:len(privateMagic)]) != privateMagic {
		t.Fatal("private key file is not stored only as the authenticated encrypted envelope")
	}
	info, err := os.Stat(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("private key mode = %04o, want 0600", info.Mode().Perm())
	}
	entity, loadedMetadata, err := manager.LoadPrivate()
	if err != nil {
		t.Fatal(err)
	}
	if entity == nil || loadedMetadata.Fingerprint != metadata.Fingerprint {
		t.Fatalf("loaded private key metadata = %+v, entity present = %t", loadedMetadata, entity != nil)
	}
	if _, err := manager.Generate("Quotes", "security@example.test", now); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("generate over existing keypair error = %v, want ErrKeyExists", err)
	}
	if err := manager.Delete(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.PublicKey(); !errors.Is(err, ErrNoKey) {
		t.Fatalf("public key after deletion error = %v, want ErrNoKey", err)
	}
}

func TestManagerSecretProviderUpdatesAndValidates(t *testing.T) {
	manager, err := New(t.TempDir(), bytes.Repeat([]byte{0x41}, 32))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	manager.SetSecretProvider(func() ([]byte, error) { return bytes.Repeat([]byte{0x42}, 32), nil })
	secret, err := manager.currentSecret()
	if err != nil || !bytes.Equal(secret, bytes.Repeat([]byte{0x42}, 32)) {
		t.Fatalf("provided installation secret = %x, %v", secret, err)
	}
	clear(secret)
	manager.SetSecretProvider(func() ([]byte, error) { return nil, errors.New("database unavailable") })
	if _, err := manager.currentSecret(); err == nil {
		t.Fatal("secret provider failure was ignored")
	}
	manager.SetSecretProvider(func() ([]byte, error) { return []byte("short"), nil })
	if _, err := manager.currentSecret(); err == nil {
		t.Fatal("invalid installation secret length was accepted")
	}
	(*Manager)(nil).SetSecretProvider(nil)
}

func TestPrivateKeyRequiresInstallationSecretAndAuthentication(t *testing.T) {
	directory := t.TempDir()
	secret := bytes.Repeat([]byte{0x42}, 32)
	manager, err := New(directory, secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.Generate("Quotes", "security@example.test", time.Now()); err != nil {
		t.Fatal(err)
	}
	wrongSecret := bytes.Repeat([]byte{0x43}, 32)
	wrongManager, err := New(directory, wrongSecret)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := wrongManager.LoadPrivate(); err == nil {
		t.Fatal("private key decrypted with the wrong installation secret")
	}
	privatePath := filepath.Join(directory, privateFilename)
	contents, err := os.ReadFile(privatePath)
	if err != nil {
		t.Fatal(err)
	}
	contents[len(contents)-1] ^= 1
	if err := os.WriteFile(privatePath, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.LoadPrivate(); err == nil {
		t.Fatal("tampered private key envelope was accepted")
	}
}

func TestPrivateKeyImportExportAndReportEncryption(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	secret := bytes.Repeat([]byte{0x51}, 32)
	manager, err := New(filepath.Join(t.TempDir(), "source"), secret)
	if err != nil {
		t.Fatal(err)
	}
	metadata, err := manager.Generate("Quotes", "security@example.test", now)
	if err != nil {
		t.Fatal(err)
	}
	private, exportedMetadata, err := manager.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(private, []byte("BEGIN PGP PRIVATE KEY BLOCK")) || exportedMetadata.Fingerprint != metadata.Fingerprint {
		t.Fatal("private export omitted the armored key or fingerprint")
	}
	targetDirectory := filepath.Join(t.TempDir(), "target")
	target, err := New(targetDirectory, secret)
	if err != nil {
		t.Fatal(err)
	}
	importedMetadata, err := target.ImportPrivate(private, "Quotes", "security@example.test", false, now)
	if err != nil {
		t.Fatal(err)
	}
	if importedMetadata.Fingerprint != metadata.Fingerprint {
		t.Fatalf("import fingerprint %q, want %q", importedMetadata.Fingerprint, metadata.Fingerprint)
	}
	if _, err := target.ImportPrivate(private, "Quotes", "security@example.test", false, now); !errors.Is(err, ErrKeyExists) {
		t.Fatalf("import over existing keypair error = %v, want ErrKeyExists", err)
	}
	plaintext := []byte("confidential vulnerability report")
	ciphertext, err := manager.EncryptReport(plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(ciphertext, []byte("BEGIN PGP MESSAGE")) {
		t.Fatal("report encryption did not produce ASCII-armored PGP message")
	}
	decrypted, err := target.DecryptReport(ciphertext)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decrypted, plaintext) {
		t.Fatalf("decrypted report = %q, want %q", decrypted, plaintext)
	}
	public, _, err := manager.PublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ValidatePublicKey(public, now); err != nil {
		t.Fatalf("validate generated public key: %v", err)
	}
	externalCiphertext, err := EncryptToPublicKey(public, plaintext, now)
	if err != nil {
		t.Fatal(err)
	}
	externalPlaintext, err := target.DecryptReport(externalCiphertext)
	if err != nil || !bytes.Equal(externalPlaintext, plaintext) {
		t.Fatalf("decrypt report encrypted through public-key API: plaintext=%q err=%v", externalPlaintext, err)
	}
	clear(private)
}

func TestPrivateKeyImportValidatesIdentityAndKeyType(t *testing.T) {
	now := time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)
	secret := bytes.Repeat([]byte{0x61}, 32)
	source, err := New(filepath.Join(t.TempDir(), "source"), secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := source.Generate("Quotes", "security@example.test", now); err != nil {
		t.Fatal(err)
	}
	private, _, err := source.ExportPrivate()
	if err != nil {
		t.Fatal(err)
	}
	target, err := New(filepath.Join(t.TempDir(), "target"), secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := target.ImportPrivate(private, "Other Project", "security@example.test", false, now); err == nil {
		t.Fatal("import accepted an unexpected project identity without confirmation")
	}
	if _, err := target.ImportPrivate(private, "Other Project", "security@example.test", true, now); err != nil {
		t.Fatalf("confirmed identity mismatch import failed: %v", err)
	}
	if _, err := ValidatePublicKey(private, now); err == nil {
		t.Fatal("public-key validation accepted a private key block")
	}
	clear(private)
}

func TestNewRequiresInstallationSecret(t *testing.T) {
	if _, err := New(t.TempDir(), []byte("short")); err == nil {
		t.Fatal("manager accepted an invalid installation secret")
	}
	if _, err := New("", bytes.Repeat([]byte{0x41}, 32)); err == nil {
		t.Fatal("manager accepted an empty key directory")
	}
}
