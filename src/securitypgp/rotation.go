package securitypgp

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	"github.com/ProtonMail/go-crypto/openpgp/packet"
)

// PrepareRotation creates and durably stages a replacement keypair. The
// staged public key includes a detached signature made by the active key. It
// never changes the active key files; callers may safely abort if their
// database transaction does not commit.
func (m *Manager) PrepareRotation(name, email string, now time.Time) (Metadata, error) {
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
	oldEntity, _, err := m.LoadPrivate()
	if err != nil {
		return Metadata{}, fmt.Errorf("load active key for rotation: %w", err)
	}
	stagePublic, stagePrivate := m.stagedPaths()
	if err := ensureAbsent(stagePublic); err != nil {
		return Metadata{}, err
	}
	if err := ensureAbsent(stagePrivate); err != nil {
		return Metadata{}, err
	}
	created := now.Truncate(time.Second)
	expires := created.AddDate(2, 0, 0)
	config := &packet.Config{Algorithm: packet.PubKeyAlgoEdDSA, Curve: packet.Curve25519, KeyLifetimeSecs: uint32(expires.Sub(created).Seconds()), Time: func() time.Time { return created }}
	entity, err := openpgp.NewEntity(strings.TrimSpace(name)+" Security", "", strings.TrimSpace(email), config)
	if err != nil {
		return Metadata{}, fmt.Errorf("generate replacement security keypair: %w", err)
	}
	publicASCII, err := serializePublic(entity)
	if err != nil {
		return Metadata{}, err
	}
	signature, err := detachedSignature(oldEntity, publicASCII)
	if err != nil {
		return Metadata{}, err
	}
	publicASCII = append(publicASCII, signature...)
	privateASCII, err := serializePrivate(entity, config)
	if err != nil {
		return Metadata{}, err
	}
	encryptedPrivate, err := m.encrypt(privateASCII)
	clear(privateASCII)
	if err != nil {
		return Metadata{}, err
	}
	if err := m.prepareDirectory(); err != nil {
		return Metadata{}, err
	}
	if err := writeStagedPair(stagePublic, stagePrivate, publicASCII, encryptedPrivate); err != nil {
		return Metadata{}, err
	}
	return metadataFor(entity), nil
}

// AbortRotation removes uncommitted staged key material. It is safe to call
// after a failed database transaction and when no rotation is pending.
func (m *Manager) AbortRotation() error {
	if m == nil {
		return errors.New("security PGP manager is nil")
	}
	publicPath, privatePath := m.stagedPaths()
	var errs []error
	for _, path := range []string{publicPath, privatePath} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove staged key file %s: %w", filepath.Base(path), err))
		}
	}
	return errors.Join(errs...)
}

// EncryptStagedReport encrypts report content to the staged replacement key.
// It is intended for the database transaction that re-encrypts stored reports
// before PromoteRotation installs the staged key as active.
func (m *Manager) EncryptStagedReport(plaintext []byte, now time.Time) ([]byte, error) {
	if m == nil {
		return nil, errors.New("security PGP manager is nil")
	}
	if len(plaintext) > maxReportSize {
		return nil, errors.New("PGP report exceeds size limit")
	}
	stagePublic, _ := m.stagedPaths()
	publicASCII, err := readKeyFile(stagePublic)
	if err != nil {
		return nil, fmt.Errorf("read staged public key: %w", err)
	}
	if end := bytes.Index(publicASCII, []byte("-----END PGP PUBLIC KEY BLOCK-----")); end >= 0 {
		publicASCII = publicASCII[:end+len("-----END PGP PUBLIC KEY BLOCK-----")]
	}
	entity, err := parsePublicKey(publicASCII, now)
	if err != nil {
		return nil, fmt.Errorf("parse staged public key: %w", err)
	}
	return encryptArmored([]*openpgp.Entity{entity}, nil, plaintext)
}

// PromoteRotation installs staged files after the database transaction has
// committed. The old encrypted private key is retained first. Staged files
// remain until both active files are installed, allowing startup recovery to
// finish safely after a crash at any point.
func (m *Manager) PromoteRotation() error {
	if m == nil {
		return errors.New("security PGP manager is nil")
	}
	stagePublic, stagePrivate := m.stagedPaths()
	activePublic, activePrivate := m.paths()
	if _, err := readKeyFile(stagePublic); err != nil {
		return fmt.Errorf("read staged public key: %w", err)
	}
	if _, err := readKeyFile(stagePrivate); err != nil {
		return fmt.Errorf("read staged encrypted private key: %w", err)
	}
	if err := m.retainActivePrivate(); err != nil {
		return err
	}
	if err := replaceFromFile(stagePrivate, activePrivate); err != nil {
		return fmt.Errorf("install rotated private key: %w", err)
	}
	if err := replaceFromFile(stagePublic, activePublic); err != nil {
		return fmt.Errorf("install rotated public key: %w", err)
	}
	if err := os.Remove(stagePrivate); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove promoted staged private key: %w", err)
	}
	if err := os.Remove(stagePublic); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove promoted staged public key: %w", err)
	}
	return syncDirectory(m.directory)
}

// RecoverRotation completes or discards a staged rotation using the database
// fingerprint commit marker. Call it during startup before accepting reports.
// A matching fingerprint means the database transaction committed and files
// must be promoted; a mismatch means the transaction did not commit.
func (m *Manager) RecoverRotation(committedFingerprint string) error {
	if m == nil {
		return errors.New("security PGP manager is nil")
	}
	stagePublic, stagePrivate := m.stagedPaths()
	_, pubErr := os.Lstat(stagePublic)
	_, privErr := os.Lstat(stagePrivate)
	if errors.Is(pubErr, os.ErrNotExist) && errors.Is(privErr, os.ErrNotExist) {
		return nil
	}
	if pubErr != nil && !errors.Is(pubErr, os.ErrNotExist) {
		return fmt.Errorf("inspect staged public key: %w", pubErr)
	}
	if privErr != nil && !errors.Is(privErr, os.ErrNotExist) {
		return fmt.Errorf("inspect staged private key: %w", privErr)
	}
	if errors.Is(pubErr, os.ErrNotExist) || errors.Is(privErr, os.ErrNotExist) {
		if _, metadata, activeErr := m.PublicKey(); activeErr == nil && strings.EqualFold(metadata.Fingerprint, strings.TrimSpace(committedFingerprint)) {
			if _, _, privateErr := m.LoadPrivate(); privateErr == nil {
				if cleanupErr := m.AbortRotation(); cleanupErr != nil {
					return cleanupErr
				}
				return nil
			}
		}
		return errors.New("rotation staging is incomplete; refusing automatic recovery")
	}
	staged, _, err := readPublicPath(stagePublic)
	if err != nil {
		return fmt.Errorf("read staged public key for recovery: %w", err)
	}
	if strings.EqualFold(strings.TrimSpace(committedFingerprint), staged.Fingerprint) {
		return m.PromoteRotation()
	}
	return m.AbortRotation()
}

// RetireOldPrivate removes the retained encrypted private key once its
// 30-day retention period has elapsed. The caller owns the retention schedule.
func (m *Manager) RetireOldPrivate() error {
	if m == nil {
		return errors.New("security PGP manager is nil")
	}
	path := filepath.Join(m.directory, retiredPrivateFilename)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("remove retained private key: %w", err)
	}
	return nil
}

func (m *Manager) stagedPaths() (string, string) {
	return filepath.Join(m.directory, stagedPublicFilename), filepath.Join(m.directory, stagedPrivateFilename)
}

func (m *Manager) prepareDirectory() error {
	if err := os.MkdirAll(m.directory, 0700); err != nil {
		return fmt.Errorf("create security key directory: %w", err)
	}
	info, err := os.Lstat(m.directory)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("security key directory must be a real directory")
	}
	if err := os.Chmod(m.directory, 0700); err != nil {
		return fmt.Errorf("secure security key directory: %w", err)
	}
	return nil
}

func (m *Manager) retainActivePrivate() error {
	_, activePrivate := m.paths()
	oldPath := filepath.Join(m.directory, retiredPrivateFilename)
	activePublic, _, err := m.PublicKey()
	if err != nil {
		return fmt.Errorf("read active public key before rotation promotion: %w", err)
	}
	activeMetadata, err := ValidatePublicKey(activePublic, time.Now())
	if err != nil {
		return err
	}
	currentFingerprint, err := m.privateFingerprint(activePrivate)
	if err != nil {
		return err
	}
	if currentFingerprint != activeMetadata.Fingerprint {
		// A crash may have installed the staged private key but not the public
		// key. In that state the old key was already retained before swapping.
		if _, err := os.Lstat(oldPath); err == nil {
			return nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("inspect retained private key: %w", err)
		}
		return errors.New("active public and private keys differ and no retained key exists")
	}
	content, err := readKeyFile(activePrivate)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("read active private key for retention: %w", err)
	}
	if err := atomicReplace(oldPath, content); err != nil {
		return fmt.Errorf("retain previous encrypted private key: %w", err)
	}
	return nil
}

func (m *Manager) privateFingerprint(path string) (string, error) {
	content, err := readKeyFile(path)
	if err != nil {
		return "", fmt.Errorf("read encrypted private key for rotation: %w", err)
	}
	if len(content) > maxPrivateSize {
		return "", errors.New("encrypted private key exceeds size limit")
	}
	privateASCII, err := m.decrypt(content)
	if err != nil {
		return "", err
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(privateASCII))
	clear(privateASCII)
	if err != nil || len(entities) != 1 || entities[0].PrivateKey == nil {
		if err == nil {
			err = errors.New("expected one private key")
		}
		return "", fmt.Errorf("parse private key for rotation: %w", err)
	}
	return metadataFor(entities[0]).Fingerprint, nil
}

func writeStagedPair(publicPath, privatePath string, publicASCII, encryptedPrivate []byte) error {
	privateTemp, err := writeTemporary(privatePath, encryptedPrivate)
	if err != nil {
		return fmt.Errorf("stage encrypted replacement private key: %w", err)
	}
	defer func() { _ = os.Remove(privateTemp) }()
	publicTemp, err := writeTemporary(publicPath, publicASCII)
	if err != nil {
		return fmt.Errorf("stage replacement public key: %w", err)
	}
	defer func() { _ = os.Remove(publicTemp) }()
	if err := os.Rename(privateTemp, privatePath); err != nil {
		return fmt.Errorf("install staged encrypted private key: %w", err)
	}
	if err := os.Rename(publicTemp, publicPath); err != nil {
		_ = os.Remove(privatePath)
		return fmt.Errorf("install staged public key: %w", err)
	}
	return syncDirectory(filepath.Dir(publicPath))
}

func detachedSignature(signer *openpgp.Entity, message []byte) ([]byte, error) {
	if signer.PrivateKey == nil || signer.PrivateKey.Encrypted {
		return nil, errors.New("active private key is not available for signing")
	}
	var output bytes.Buffer
	if err := openpgp.ArmoredDetachSign(&output, signer, bytes.NewReader(message), nil); err != nil {
		return nil, fmt.Errorf("sign replacement public key: %w", err)
	}
	return output.Bytes(), nil
}

func readPublicPath(path string) (Metadata, []byte, error) {
	content, err := readKeyFile(path)
	if err != nil {
		return Metadata{}, nil, err
	}
	block, err := armor.Decode(bytes.NewReader(content))
	if err != nil || block.Type != openpgp.PublicKeyType {
		if err == nil {
			err = errors.New("expected ASCII-armored public key")
		}
		return Metadata{}, nil, err
	}
	entities, err := openpgp.ReadArmoredKeyRing(bytes.NewReader(content))
	if err != nil || len(entities) != 1 {
		if err == nil {
			err = errors.New("expected exactly one public key")
		}
		return Metadata{}, nil, err
	}
	return metadataFor(entities[0]), content, nil
}

func ensureAbsent(path string) error {
	if _, err := os.Lstat(path); err == nil {
		return errors.New("a staged PGP rotation already exists")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect staged key path: %w", err)
	}
	return nil
}

func replaceFromFile(source, destination string) error {
	content, err := readKeyFile(source)
	if err != nil {
		return err
	}
	return atomicReplace(destination, content)
}

func atomicReplace(destination string, contents []byte) error {
	temporary, err := writeTemporary(destination, contents)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(temporary) }()
	if err := os.Rename(temporary, destination); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(destination))
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	if err := directory.Sync(); err != nil && !errors.Is(err, io.ErrClosedPipe) {
		return err
	}
	return nil
}
