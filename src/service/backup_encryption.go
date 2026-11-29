package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"fmt"
	"io"

	"golang.org/x/crypto/argon2"
)

const (
	backupEncryptionHeader = "QBK1"
	backupSaltSize         = 16
	backupNonceSize        = 12
	backupArgonTime        = 3
	backupArgonMemory      = 64 * 1024
	backupArgonThreads     = 1
)

func encryptBackup(plaintext []byte, password string) ([]byte, error) {
	if password == "" {
		return nil, fmt.Errorf("backup password is empty")
	}
	salt := make([]byte, backupSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generate backup salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, backupArgonTime, backupArgonMemory, backupArgonThreads, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize backup encryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize backup authentication: %w", err)
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate backup nonce: %w", err)
	}
	result := make([]byte, len(backupEncryptionHeader)+len(salt)+len(nonce))
	copy(result, backupEncryptionHeader)
	copy(result[len(backupEncryptionHeader):], salt)
	copy(result[len(backupEncryptionHeader)+len(salt):], nonce)
	return aead.Seal(result, nonce, plaintext, []byte(backupEncryptionHeader)), nil
}

func decryptBackup(ciphertext []byte, password string) ([]byte, error) {
	headerSize := len(backupEncryptionHeader) + backupSaltSize + backupNonceSize
	if len(ciphertext) <= headerSize || string(ciphertext[:len(backupEncryptionHeader)]) != backupEncryptionHeader {
		return nil, fmt.Errorf("invalid encrypted backup format")
	}
	if password == "" {
		return nil, fmt.Errorf("backup password is required")
	}
	salt := ciphertext[len(backupEncryptionHeader) : len(backupEncryptionHeader)+backupSaltSize]
	nonce := ciphertext[len(backupEncryptionHeader)+backupSaltSize : headerSize]
	key := argon2.IDKey([]byte(password), salt, backupArgonTime, backupArgonMemory, backupArgonThreads, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize backup decryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize backup authentication: %w", err)
	}
	plaintext, err := aead.Open(nil, nonce, ciphertext[headerSize:], []byte(backupEncryptionHeader))
	if err != nil {
		return nil, fmt.Errorf("backup password is invalid or encrypted data is corrupt")
	}
	return plaintext, nil
}
