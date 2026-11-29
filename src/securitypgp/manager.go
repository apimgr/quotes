package securitypgp

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
	"golang.org/x/crypto/hkdf"
)

const (
	publicFilename         = "pgp.pub.asc"
	privateFilename        = "pgp.priv.asc.enc"
	stagedPublicFilename   = "pgp.pub.asc.new"
	stagedPrivateFilename  = "pgp.priv.asc.enc.new"
	retiredPrivateFilename = "pgp.priv.old.asc.enc"
	privateMagic           = "QPGP\x01"
	maxPrivateSize         = 1 << 20
	maxReportSize          = 1 << 20
	maxPublicSize          = 16 << 10
)

var (
	ErrKeyExists        = errors.New("security PGP keypair already exists")
	ErrNoKey            = errors.New("security PGP keypair does not exist")
	ErrIdentityMismatch = errors.New("imported key identity does not match the expected project identity")
)

// Metadata describes the public identity and validity interval of the keypair.
type Metadata struct {
	Fingerprint string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

// Manager stores an OpenPGP keypair encrypted with key material derived from
// the installation secret.
type Manager struct {
	directory      string
	secret         []byte
	secretMu       sync.RWMutex
	secretProvider func() ([]byte, error)
	publishMu      sync.Mutex
}

// New creates a manager for a project security key directory.
func New(directory string, installationSecret []byte) (*Manager, error) {
	directory = strings.TrimSpace(directory)
	if directory == "" {
		return nil, errors.New("security key directory is required")
	}
	if len(installationSecret) != 32 {
		return nil, errors.New("installation secret must contain exactly 32 bytes")
	}
	return &Manager{directory: filepath.Clean(directory), secret: bytes.Clone(installationSecret)}, nil
}

// Close clears the manager's copy of the installation secret.
func (m *Manager) Close() {
	if m == nil {
		return
	}
	m.secretMu.Lock()
	defer m.secretMu.Unlock()
	clear(m.secret)
	m.secret = nil
	m.secretProvider = nil
}

// SetSecretProvider lets a live manager use the current database secret after
// an authorized installation-secret rotation.
func (m *Manager) SetSecretProvider(provider func() ([]byte, error)) {
	if m == nil {
		return
	}
	m.secretMu.Lock()
	m.secretProvider = provider
	m.secretMu.Unlock()
}

func (m *Manager) currentSecret() ([]byte, error) {
	m.secretMu.RLock()
	provider := m.secretProvider
	secret := bytes.Clone(m.secret)
	m.secretMu.RUnlock()
	if provider == nil {
		if len(secret) != 32 {
			clear(secret)
			return nil, errors.New("installation secret is unavailable")
		}
		return secret, nil
	}
	clear(secret)
	secret, err := provider()
	if err != nil {
		return nil, err
	}
	if len(secret) != 32 {
		clear(secret)
		return nil, errors.New("installation secret is unavailable")
	}
	return secret, nil
}

// Generate creates the project's Ed25519/Curve25519 keypair and persists it.
func (m *Manager) Generate(name, email string, now time.Time) (Metadata, error) {
	if m == nil {
		return Metadata{}, errors.New("security PGP manager is nil")
	}
	if strings.TrimSpace(name) == "" || strings.TrimSpace(email) == "" {
		return Metadata{}, errors.New("security key identity name and email are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	publicPath, privatePath := m.paths()
	if _, err := os.Lstat(publicPath); err == nil {
		return Metadata{}, ErrKeyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return Metadata{}, fmt.Errorf("inspect public key path: %w", err)
	}
	if _, err := os.Lstat(privatePath); err == nil {
		return Metadata{}, ErrKeyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return Metadata{}, fmt.Errorf("inspect private key path: %w", err)
	}

	created := now.Truncate(time.Second)
	expires := created.AddDate(2, 0, 0)
	packetConfig := &packet.Config{
		Algorithm:       packet.PubKeyAlgoEdDSA,
		Curve:           packet.Curve25519,
		KeyLifetimeSecs: uint32(expires.Sub(created).Seconds()),
		Time:            func() time.Time { return created },
	}
	entity, err := openpgp.NewEntity(strings.TrimSpace(name)+" Security", "", strings.TrimSpace(email), packetConfig)
	if err != nil {
		return Metadata{}, fmt.Errorf("generate security keypair: %w", err)
	}
	publicASCII, err := serializePublic(entity)
	if err != nil {
		return Metadata{}, err
	}
	privateASCII, err := serializePrivate(entity, packetConfig)
	if err != nil {
		return Metadata{}, err
	}
	encryptedPrivate, err := m.encrypt(privateASCII)
	clear(privateASCII)
	if err != nil {
		return Metadata{}, err
	}
	if err := os.MkdirAll(m.directory, 0700); err != nil {
		return Metadata{}, fmt.Errorf("create security key directory: %w", err)
	}
	info, err := os.Lstat(m.directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Metadata{}, errors.New("security key directory must be a real directory")
	}
	if err := os.Chmod(m.directory, 0700); err != nil {
		return Metadata{}, fmt.Errorf("secure security key directory: %w", err)
	}
	if err := installPair(publicPath, privatePath, publicASCII, encryptedPrivate); err != nil {
		return Metadata{}, err
	}
	return metadataFor(entity), nil
}

// PublicKey returns the ASCII-armored public key and its fingerprint.
func (m *Manager) PublicKey() ([]byte, Metadata, error) {
	if m == nil {
		return nil, Metadata{}, errors.New("security PGP manager is nil")
	}
	path, _ := m.paths()
	content, err := readKeyFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, Metadata{}, ErrNoKey
	}
	if err != nil {
		return nil, Metadata{}, fmt.Errorf("read public key: %w", err)
	}
	if len(content) > maxPublicSize {
		return nil, Metadata{}, errors.New("public key exceeds size limit")
	}
	block, err := armor.Decode(bytes.NewReader(content))
	if err != nil || block.Type != openpgp.PublicKeyType {
		if err == nil {
			err = errors.New("expected an ASCII-armored public key")
		}
		return nil, Metadata{}, fmt.Errorf("parse public key armor: %w", err)
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(content))
	if err != nil || len(entities) != 1 {
		if err == nil {
			err = errors.New("expected exactly one public key")
		}
		return nil, Metadata{}, fmt.Errorf("parse public key: %w", err)
	}
	if entities[0].PrivateKey != nil {
		return nil, Metadata{}, errors.New("public key file contains private key material")
	}
	return content, metadataFor(entities[0]), nil
}

// LoadPrivate decrypts and parses the private key. Callers must not retain the
// returned entity longer than the cryptographic operation requires.
func (m *Manager) LoadPrivate() (*openpgp.Entity, Metadata, error) {
	if m == nil {
		return nil, Metadata{}, errors.New("security PGP manager is nil")
	}
	_, metadata, err := m.PublicKey()
	if err != nil {
		return nil, Metadata{}, err
	}
	_, privatePath := m.paths()
	encrypted, err := readKeyFile(privatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, Metadata{}, ErrNoKey
	}
	if err != nil {
		return nil, Metadata{}, fmt.Errorf("read encrypted private key: %w", err)
	}
	if len(encrypted) > maxPrivateSize {
		return nil, Metadata{}, errors.New("encrypted private key exceeds size limit")
	}
	privateASCII, err := m.decrypt(encrypted)
	if err != nil {
		return nil, Metadata{}, err
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(privateASCII))
	clear(privateASCII)
	if err != nil || len(entities) != 1 {
		if err == nil {
			err = errors.New("expected exactly one private key")
		}
		return nil, Metadata{}, fmt.Errorf("parse private key: %w", err)
	}
	entity := entities[0]
	if entity.PrivateKey == nil {
		return nil, Metadata{}, errors.New("private key file contains no private key material")
	}
	if subtle.ConstantTimeCompare(entity.PrimaryKey.Fingerprint[:], mustFingerprint(metadata.Fingerprint)) != 1 {
		return nil, Metadata{}, errors.New("public and private key fingerprints do not match")
	}
	return entity, metadata, nil
}

// Delete removes the public and encrypted private key files.
func (m *Manager) Delete() error {
	if m == nil {
		return errors.New("security PGP manager is nil")
	}
	publicPath, privatePath := m.paths()
	if err := os.Remove(privatePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove encrypted private key: %w", err)
	}
	if err := os.Remove(publicPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove public key: %w", err)
	}
	return nil
}

// ExportPrivate returns the decrypted ASCII-armored private key for an
// already-authorized maintenance operation. Callers must clear the returned
// bytes after securely writing them.
func (m *Manager) ExportPrivate() ([]byte, Metadata, error) {
	entity, metadata, err := m.LoadPrivate()
	if err != nil {
		return nil, Metadata{}, err
	}
	contents, err := serializePrivate(entity, nil)
	if err != nil {
		return nil, Metadata{}, err
	}
	return contents, metadata, nil
}

// ImportPrivate validates and installs one ASCII-armored private key. Existing
// key files are never overwritten. A mismatched identity requires an explicit
// allowIdentityMismatch confirmation from the authorized maintenance caller.
func (m *Manager) ImportPrivate(armoredPrivate []byte, appName, email string, allowIdentityMismatch bool, now time.Time) (Metadata, error) {
	if m == nil {
		return Metadata{}, errors.New("security PGP manager is nil")
	}
	if len(armoredPrivate) == 0 || len(armoredPrivate) > maxPrivateSize {
		return Metadata{}, errors.New("private key input is empty or exceeds size limit")
	}
	if strings.TrimSpace(appName) == "" || strings.TrimSpace(email) == "" {
		return Metadata{}, errors.New("expected project app name and security email are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	block, err := armor.Decode(bytes.NewReader(armoredPrivate))
	if err != nil || block.Type != openpgp.PrivateKeyType {
		if err == nil {
			err = errors.New("expected an ASCII-armored private key")
		}
		return Metadata{}, fmt.Errorf("validate private key armor: %w", err)
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armoredPrivate))
	if err != nil || len(entities) != 1 {
		if err == nil {
			err = errors.New("expected exactly one private key")
		}
		return Metadata{}, fmt.Errorf("parse private key: %w", err)
	}
	entity := entities[0]
	if entity.PrivateKey == nil {
		return Metadata{}, errors.New("imported key contains no private key material")
	}
	if _, ok := entity.SigningKey(now); !ok {
		return Metadata{}, errors.New("imported key has no valid signing key")
	}
	if _, ok := entity.EncryptionKey(now); !ok {
		return Metadata{}, errors.New("imported key has no valid encryption key")
	}
	if !hasExpectedIdentity(entity, appName, email) && !allowIdentityMismatch {
		return Metadata{}, ErrIdentityMismatch
	}
	publicASCII, err := serializePublic(entity)
	if err != nil {
		return Metadata{}, err
	}
	privateASCII, err := serializePrivate(entity, nil)
	if err != nil {
		return Metadata{}, err
	}
	encryptedPrivate, err := m.encrypt(privateASCII)
	clear(privateASCII)
	if err != nil {
		return Metadata{}, err
	}
	publicPath, privatePath := m.paths()
	if _, err := os.Lstat(publicPath); err == nil {
		return Metadata{}, ErrKeyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return Metadata{}, fmt.Errorf("inspect public key path: %w", err)
	}
	if _, err := os.Lstat(privatePath); err == nil {
		return Metadata{}, ErrKeyExists
	} else if !errors.Is(err, os.ErrNotExist) {
		return Metadata{}, fmt.Errorf("inspect private key path: %w", err)
	}
	if err := os.MkdirAll(m.directory, 0700); err != nil {
		return Metadata{}, fmt.Errorf("create security key directory: %w", err)
	}
	info, err := os.Lstat(m.directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return Metadata{}, errors.New("security key directory must be a real directory")
	}
	if err := os.Chmod(m.directory, 0700); err != nil {
		return Metadata{}, fmt.Errorf("secure security key directory: %w", err)
	}
	if err := installPair(publicPath, privatePath, publicASCII, encryptedPrivate); err != nil {
		return Metadata{}, err
	}
	return metadataFor(entity), nil
}

// ValidatePublicKey checks one externally supplied, ASCII-armored encryption
// key and returns its fingerprint and validity metadata.
func ValidatePublicKey(armoredPublic []byte, now time.Time) (Metadata, error) {
	entity, err := parsePublicKey(armoredPublic, now)
	if err != nil {
		return Metadata{}, err
	}
	return metadataFor(entity), nil
}

// EncryptToPublicKey encrypts a bounded report or acknowledgment to one
// validated ASCII-armored OpenPGP public key.
func EncryptToPublicKey(armoredPublic, plaintext []byte, now time.Time) ([]byte, error) {
	if len(plaintext) > maxReportSize {
		return nil, errors.New("PGP plaintext exceeds size limit")
	}
	entity, err := parsePublicKey(armoredPublic, now)
	if err != nil {
		return nil, err
	}
	return encryptArmored([]*openpgp.Entity{entity}, nil, plaintext)
}

// EncryptReport encrypts report content to this project's public key.
func (m *Manager) EncryptReport(plaintext []byte, now time.Time) ([]byte, error) {
	if len(plaintext) > maxReportSize {
		return nil, errors.New("PGP report exceeds size limit")
	}
	armoredPublic, _, err := m.PublicKey()
	if err != nil {
		return nil, err
	}
	entity, err := parsePublicKey(armoredPublic, now)
	if err != nil {
		return nil, err
	}
	return encryptArmored([]*openpgp.Entity{entity}, nil, plaintext)
}

// DecryptReport decrypts one ASCII-armored message addressed to this project's
// key and returns the authenticated plaintext to the caller in memory.
func (m *Manager) DecryptReport(armoredMessage []byte) ([]byte, error) {
	if len(armoredMessage) == 0 || len(armoredMessage) > maxReportSize*2 {
		return nil, errors.New("PGP message is empty or exceeds size limit")
	}
	block, err := armor.Decode(bytes.NewReader(armoredMessage))
	if err != nil || block.Type != openpgp.MessageType {
		if err == nil {
			err = errors.New("expected an ASCII-armored PGP message")
		}
		return nil, fmt.Errorf("validate PGP message armor: %w", err)
	}
	entity, _, err := m.LoadPrivate()
	if err != nil {
		return nil, err
	}
	message, err := openpgp.ReadMessage(block.Body, openpgp.EntityList{entity}, nil, nil)
	if err != nil {
		return nil, fmt.Errorf("read encrypted report: %w", err)
	}
	plaintext, err := io.ReadAll(io.LimitReader(message.UnverifiedBody, maxReportSize+1))
	if err != nil {
		clear(plaintext)
		return nil, fmt.Errorf("decrypt report body: %w", err)
	}
	if len(plaintext) > maxReportSize {
		clear(plaintext)
		return nil, errors.New("decrypted report exceeds size limit")
	}
	if message.SignatureError != nil {
		clear(plaintext)
		return nil, fmt.Errorf("verify report integrity: %w", message.SignatureError)
	}
	return plaintext, nil
}

func (m *Manager) encrypt(plaintext []byte) ([]byte, error) {
	secret, err := m.currentSecret()
	if err != nil {
		return nil, err
	}
	defer clear(secret)
	key, err := deriveKey(secret)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize private-key encryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize private-key encryption: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate private-key nonce: %w", err)
	}
	result := make([]byte, len(privateMagic)+len(nonce), len(privateMagic)+len(nonce)+len(plaintext)+aead.Overhead())
	copy(result, privateMagic)
	copy(result[len(privateMagic):], nonce)
	return aead.Seal(result, nonce, plaintext, []byte(privateMagic)), nil
}

func (m *Manager) decrypt(encrypted []byte) ([]byte, error) {
	if len(encrypted) < len(privateMagic)+12+16 || string(encrypted[:len(privateMagic)]) != privateMagic {
		return nil, errors.New("encrypted private key has an invalid header")
	}
	secret, err := m.currentSecret()
	if err != nil {
		return nil, err
	}
	defer clear(secret)
	key, err := deriveKey(secret)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize private-key decryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize private-key decryption: %w", err)
	}
	nonceStart, nonceEnd := len(privateMagic), len(privateMagic)+aead.NonceSize()
	plaintext, err := aead.Open(nil, encrypted[nonceStart:nonceEnd], encrypted[nonceEnd:], []byte(privateMagic))
	if err != nil {
		return nil, errors.New("decrypt private key: authentication failed")
	}
	return plaintext, nil
}

func deriveKey(secret []byte) ([]byte, error) {
	if len(secret) != 32 {
		return nil, errors.New("installation secret is unavailable")
	}
	reader := hkdf.New(sha256.New, secret, nil, []byte("quotes/security-pgp-private-key/v1"))
	key := make([]byte, 32)
	if _, err := io.ReadFull(reader, key); err != nil {
		return nil, fmt.Errorf("derive private-key encryption key: %w", err)
	}
	return key, nil
}

func serializePrivate(entity *openpgp.Entity, config *packet.Config) ([]byte, error) {
	var output bytes.Buffer
	block, err := armor.Encode(&output, openpgp.PrivateKeyType, nil)
	if err != nil {
		return nil, fmt.Errorf("armor private key: %w", err)
	}
	if err := entity.SerializePrivate(block, config); err != nil {
		_ = block.Close()
		return nil, fmt.Errorf("serialize private key: %w", err)
	}
	if err := block.Close(); err != nil {
		return nil, fmt.Errorf("finish private key armor: %w", err)
	}
	return output.Bytes(), nil
}

func serializePublic(entity *openpgp.Entity) ([]byte, error) {
	var output bytes.Buffer
	block, err := armor.Encode(&output, openpgp.PublicKeyType, nil)
	if err != nil {
		return nil, fmt.Errorf("armor public key: %w", err)
	}
	if err := entity.Serialize(block); err != nil {
		_ = block.Close()
		return nil, fmt.Errorf("serialize public key: %w", err)
	}
	if err := block.Close(); err != nil {
		return nil, fmt.Errorf("finish public key armor: %w", err)
	}
	return output.Bytes(), nil
}

func writeTemporary(destination string, contents []byte) (string, error) {
	file, err := os.CreateTemp(filepath.Dir(destination), ".pgp-key-*")
	if err != nil {
		return "", err
	}
	name := file.Name()
	if err := file.Chmod(0600); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if _, err := file.Write(contents); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		_ = os.Remove(name)
		return "", err
	}
	if err := file.Close(); err != nil {
		_ = os.Remove(name)
		return "", err
	}
	return name, nil
}

func installPair(publicPath, privatePath string, publicASCII, encryptedPrivate []byte) error {
	privateTemp, err := writeTemporary(privatePath, encryptedPrivate)
	if err != nil {
		return fmt.Errorf("stage encrypted private key: %w", err)
	}
	defer func() { _ = os.Remove(privateTemp) }()
	publicTemp, err := writeTemporary(publicPath, publicASCII)
	if err != nil {
		return fmt.Errorf("stage public key: %w", err)
	}
	defer func() { _ = os.Remove(publicTemp) }()
	if err := os.Rename(privateTemp, privatePath); err != nil {
		return fmt.Errorf("install encrypted private key: %w", err)
	}
	if err := os.Rename(publicTemp, publicPath); err != nil {
		_ = os.Remove(privatePath)
		return fmt.Errorf("install public key: %w", err)
	}
	return nil
}

func metadataFor(entity *openpgp.Entity) Metadata {
	primary := entity.PrimaryKey
	created := primary.CreationTime.UTC()
	metadata := Metadata{
		Fingerprint: strings.ToUpper(hex.EncodeToString(primary.Fingerprint[:])),
		CreatedAt:   created,
	}
	if selfSignature, _ := entity.PrimarySelfSignature(); selfSignature != nil && selfSignature.KeyLifetimeSecs != nil {
		metadata.ExpiresAt = created.Add(time.Duration(*selfSignature.KeyLifetimeSecs) * time.Second)
	}
	return metadata
}

func hasExpectedIdentity(entity *openpgp.Entity, appName, email string) bool {
	expected := strings.TrimSpace(appName) + " Security <" + strings.TrimSpace(email) + ">"
	for _, identity := range entity.Identities {
		if identity.UserId != nil && identity.UserId.Id == expected {
			return true
		}
	}
	return false
}

func parsePublicKey(armoredPublic []byte, now time.Time) (*openpgp.Entity, error) {
	if len(armoredPublic) == 0 || len(armoredPublic) > maxPublicSize {
		return nil, errors.New("public key input is empty or exceeds size limit")
	}
	block, err := armor.Decode(bytes.NewReader(armoredPublic))
	if err != nil || block.Type != openpgp.PublicKeyType {
		if err == nil {
			err = errors.New("expected an ASCII-armored public key")
		}
		return nil, fmt.Errorf("validate public key armor: %w", err)
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(armoredPublic))
	if err != nil || len(entities) != 1 {
		if err == nil {
			err = errors.New("expected exactly one public key")
		}
		return nil, fmt.Errorf("parse public key: %w", err)
	}
	entity := entities[0]
	if entity.PrivateKey != nil {
		return nil, errors.New("public key input contains private key material")
	}
	if now.IsZero() {
		now = time.Now()
	}
	if _, ok := entity.EncryptionKey(now); !ok {
		return nil, errors.New("public key has no valid encryption key")
	}
	return entity, nil
}

func encryptArmored(recipients []*openpgp.Entity, signer *openpgp.Entity, plaintext []byte) ([]byte, error) {
	var output bytes.Buffer
	armorWriter, err := armor.Encode(&output, openpgp.MessageType, nil)
	if err != nil {
		return nil, fmt.Errorf("armor encrypted message: %w", err)
	}
	messageWriter, err := openpgp.Encrypt(armorWriter, recipients, signer, nil, nil)
	if err != nil {
		_ = armorWriter.Close()
		return nil, fmt.Errorf("encrypt PGP message: %w", err)
	}
	if _, err := messageWriter.Write(plaintext); err != nil {
		_ = messageWriter.Close()
		_ = armorWriter.Close()
		return nil, fmt.Errorf("write encrypted PGP message: %w", err)
	}
	if err := messageWriter.Close(); err != nil {
		_ = armorWriter.Close()
		return nil, fmt.Errorf("finish encrypted PGP message: %w", err)
	}
	if err := armorWriter.Close(); err != nil {
		return nil, fmt.Errorf("finish encrypted message armor: %w", err)
	}
	return output.Bytes(), nil
}

func (m *Manager) paths() (string, string) {
	return filepath.Join(m.directory, publicFilename), filepath.Join(m.directory, privateFilename)
}

func readKeyFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("security key path is not a regular file")
	}
	return os.ReadFile(path)
}

func mustFingerprint(value string) []byte {
	decoded, err := hex.DecodeString(value)
	if err != nil {
		return nil
	}
	return decoded
}
