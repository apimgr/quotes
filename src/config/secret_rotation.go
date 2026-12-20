package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// StageEncryptionKeyRotation writes a fully re-encrypted secrets document to
// secrets.yml.new. The staged document is inactive until its caller has
// durably wrapped the previous key in the database.
func StageEncryptionKeyRotation(path string, currentKey, nextKey []byte) error {
	if len(currentKey) != 32 || len(nextKey) != 32 {
		return errors.New("encryption keys must contain exactly 32 bytes")
	}
	document, err := readYAMLMapIfExists(path)
	if err != nil {
		return fmt.Errorf("read secrets for key rotation: %w", err)
	}
	if err := reencryptSecretValues(document, currentKey, nextKey); err != nil {
		return fmt.Errorf("reencrypt secrets configuration: %w", err)
	}
	setYAMLPathOverride(document, []string{"server", "security", "encryption_key"}, base64.StdEncoding.EncodeToString(nextKey))
	setYAMLPathOverride(document, []string{"server", "security", "encryption_key_version"}, 1)
	content, err := yaml.Marshal(canonicalSecretsDocument(document))
	if err != nil {
		return fmt.Errorf("encode staged secrets: %w", err)
	}
	return atomicWriteConfig(path+".new", content, 0600)
}

// InstallStagedEncryptionKey atomically promotes secrets.yml.new and syncs its
// directory so a successful return is durable across a system crash.
func InstallStagedEncryptionKey(path string) error {
	staged := path + ".new"
	info, err := os.Lstat(staged)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("staged secrets file is not a regular file")
	}
	if err := os.Chmod(staged, 0600); err != nil {
		return err
	}
	if err := os.Rename(staged, path); err != nil {
		return err
	}
	return syncDirectory(filepath.Dir(path))
}

// ReadEncryptionKey returns the AES key stored in a secrets YAML document.
func ReadEncryptionKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("secrets path is not a regular file")
	}
	document, err := readYAMLMapIfExists(path)
	if err != nil {
		return nil, err
	}
	value := strings.TrimSpace(fmt.Sprint(getYAMLPathValue(document, []string{"server", "security", "encryption_key"})))
	key, err := base64.StdEncoding.DecodeString(value)
	if err != nil || len(key) != 32 {
		return nil, errors.New("configuration encryption key is invalid")
	}
	return key, nil
}

func reencryptSecretValues(value interface{}, currentKey, nextKey []byte) error {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			updated, err := reencryptedSecretValue(child, currentKey, nextKey)
			if err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			typed[key] = updated
		}
	case []interface{}:
		for index, child := range typed {
			updated, err := reencryptedSecretValue(child, currentKey, nextKey)
			if err != nil {
				return fmt.Errorf("item %d: %w", index, err)
			}
			typed[index] = updated
		}
	}
	return nil
}

func reencryptedSecretValue(value interface{}, currentKey, nextKey []byte) (interface{}, error) {
	switch typed := value.(type) {
	case map[string]interface{}:
		if err := reencryptSecretValues(typed, currentKey, nextKey); err != nil {
			return nil, err
		}
	case []interface{}:
		if err := reencryptSecretValues(typed, currentKey, nextKey); err != nil {
			return nil, err
		}
	case string:
		if strings.HasPrefix(typed, "enc:v1:") {
			plaintext, err := DecryptSecretValue(typed, currentKey)
			if err != nil {
				return nil, err
			}
			return EncryptSecretValue(plaintext, nextKey)
		}
	}
	return value, nil
}
