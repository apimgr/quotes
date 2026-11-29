package securitypgp

import (
	"bytes"
	"errors"
	"fmt"
	"os"
)

// ReencryptPrivateKey rewrites the stored private key under a replacement
// installation secret while preserving the public identity.
func (m *Manager) ReencryptPrivateKey(nextSecret []byte) error {
	if err := m.StagePrivateKeyReencryption(nextSecret); err != nil {
		if errors.Is(err, ErrNoKey) {
			return nil
		}
		return err
	}
	return m.PromotePrivateKeyReencryption()
}

// StagePrivateKeyReencryption prepares a replacement private-key file without
// changing the active key file.
func (m *Manager) StagePrivateKeyReencryption(nextSecret []byte) error {
	if len(nextSecret) != 32 {
		return fmt.Errorf("installation secret must contain exactly 32 bytes")
	}
	privateASCII, _, err := m.ExportPrivate()
	if err != nil {
		return err
	}
	defer clear(privateASCII)
	replacement, err := New(m.directory, nextSecret)
	if err != nil {
		return err
	}
	defer replacement.Close()
	buffer := new(bytes.Buffer)
	if err := encryptPrivateBytes(replacement, buffer, privateASCII); err != nil {
		return err
	}
	_, privatePath := m.paths()
	temporary, err := writeTemporary(privatePath+".new", buffer.Bytes())
	if err != nil {
		return fmt.Errorf("stage re-encrypted private key: %w", err)
	}
	defer func() { _ = os.Remove(temporary) }()
	if err := os.Rename(temporary, privatePath+".new"); err != nil {
		return fmt.Errorf("stage re-encrypted private key: %w", err)
	}
	return syncDirectory(m.directory)
}

// PromotePrivateKeyReencryption atomically activates a staged private key.
func (m *Manager) PromotePrivateKeyReencryption() error {
	_, privatePath := m.paths()
	staged := privatePath + ".new"
	if err := os.Rename(staged, privatePath); err != nil {
		return fmt.Errorf("install re-encrypted private key: %w", err)
	}
	return syncDirectory(m.directory)
}

// RecoverPrivateKeyReencryption completes promotion after a crash between the
// installation-secret database commit and the private-key rename.
func (m *Manager) RecoverPrivateKeyReencryption() error {
	_, privatePath := m.paths()
	staged := privatePath + ".new"
	if _, err := os.Lstat(staged); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	if _, _, err := m.LoadPrivate(); err == nil {
		return os.Remove(staged)
	}
	if err := m.PromotePrivateKeyReencryption(); err != nil {
		return err
	}
	_, _, err := m.LoadPrivate()
	return err
}

func encryptPrivateBytes(manager *Manager, destination *bytes.Buffer, plaintext []byte) error {
	encrypted, err := manager.encrypt(plaintext)
	if err != nil {
		return err
	}
	_, err = destination.Write(encrypted)
	return err
}
