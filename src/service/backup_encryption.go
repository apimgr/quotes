package service

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	backupEncryptionHeader = "BKUP1"
	backupSaltSize         = 16
	backupNonceSize        = 12
	backupArgonTime        = 3
	backupArgonMemory      = 65536
	backupArgonThreads     = 4
	backupHeaderFixedSize  = 55
)

type backupEncryptionInfo struct {
	header  []byte
	salt    []byte
	nonce   []byte
	memory  uint32
	time    uint32
	threads uint32
	keyID   string
	base    string
}

func encryptBackup(plaintext []byte, password string, baseBackup ...string) ([]byte, error) {
	if password == "" {
		return nil, fmt.Errorf("backup password is empty")
	}
	base := ""
	if len(baseBackup) > 0 {
		base = baseBackup[0]
	}
	if len(base) > 255 || !utf8.ValidString(base) || strings.ContainsAny(base, `/\\`) || (base != "" && (base == "." || base == "..")) {
		return nil, fmt.Errorf("invalid incremental base backup name")
	}
	salt := make([]byte, backupSaltSize)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generate backup salt: %w", err)
	}
	nonce := make([]byte, backupNonceSize)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, fmt.Errorf("generate backup nonce: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, backupArgonTime, backupArgonMemory, backupArgonThreads, 32)
	keyID := backupKeyID(key)
	header := make([]byte, 0, backupHeaderFixedSize+len(base))
	header = append(header, backupEncryptionHeader...)
	header = append(header, salt...)
	var params [12]byte
	binary.BigEndian.PutUint32(params[0:4], backupArgonMemory)
	binary.BigEndian.PutUint32(params[4:8], backupArgonTime)
	binary.BigEndian.PutUint32(params[8:12], backupArgonThreads)
	header = append(header, params[:]...)
	header = append(header, nonce...)
	header = append(header, keyID...)
	var baseSize [2]byte
	binary.BigEndian.PutUint16(baseSize[:], uint16(len(base)))
	header = append(header, baseSize[:]...)
	header = append(header, base...)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize backup encryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize backup authentication: %w", err)
	}
	return aead.Seal(header, nonce, plaintext, header), nil
}

func decryptBackup(ciphertext []byte, password string) ([]byte, error) {
	info, err := parseBackupEncryptionHeader(ciphertext)
	if err != nil {
		return nil, err
	}
	if password == "" {
		return nil, fmt.Errorf("backup password is required")
	}
	key := argon2.IDKey([]byte(password), info.salt, info.time, info.memory, uint8(info.threads), 32)
	if !hmac.Equal([]byte(backupKeyID(key)), []byte(info.keyID)) {
		return nil, fmt.Errorf("backup password is invalid or encrypted data is corrupt")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("initialize backup decryption: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("initialize backup authentication: %w", err)
	}
	plaintext, err := aead.Open(nil, info.nonce, ciphertext[len(info.header):], info.header)
	if err != nil {
		return nil, fmt.Errorf("backup password is invalid or encrypted data is corrupt")
	}
	return plaintext, nil
}

func parseBackupEncryptionHeader(data []byte) (backupEncryptionInfo, error) {
	if len(data) < backupHeaderFixedSize || string(data[:5]) != backupEncryptionHeader {
		return backupEncryptionInfo{}, fmt.Errorf("invalid encrypted backup format")
	}
	info := backupEncryptionInfo{}
	info.salt = append([]byte(nil), data[5:21]...)
	info.memory = binary.BigEndian.Uint32(data[21:25])
	info.time = binary.BigEndian.Uint32(data[25:29])
	info.threads = binary.BigEndian.Uint32(data[29:33])
	info.nonce = append([]byte(nil), data[33:45]...)
	info.keyID = string(data[45:53])
	baseLen := int(binary.BigEndian.Uint16(data[53:55]))
	if baseLen > 255 || len(data) < backupHeaderFixedSize+baseLen || info.memory != backupArgonMemory || info.time != backupArgonTime || info.threads != backupArgonThreads {
		return backupEncryptionInfo{}, fmt.Errorf("invalid encrypted backup header parameters")
	}
	if len(info.keyID) != 8 {
		return backupEncryptionInfo{}, fmt.Errorf("invalid encrypted backup key identifier")
	}
	if _, err := hex.DecodeString(info.keyID); err != nil || strings.ToLower(info.keyID) != info.keyID {
		return backupEncryptionInfo{}, fmt.Errorf("invalid encrypted backup key identifier")
	}
	info.base = string(data[backupHeaderFixedSize : backupHeaderFixedSize+baseLen])
	if !utf8.ValidString(info.base) || strings.ContainsAny(info.base, `/\\`) || (info.base != "" && (info.base == "." || info.base == "..")) {
		return backupEncryptionInfo{}, fmt.Errorf("invalid encrypted backup base name")
	}
	info.header = append([]byte(nil), data[:backupHeaderFixedSize+baseLen]...)
	return info, nil
}

func backupKeyID(key []byte) string {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte("key-id"))
	return hex.EncodeToString(mac.Sum(nil))[:8]
}

func backupPasswordMatches(info backupEncryptionInfo, password string) bool {
	if password == "" {
		return false
	}
	key := argon2.IDKey([]byte(password), info.salt, info.time, info.memory, uint8(info.threads), 32)
	return hmac.Equal([]byte(backupKeyID(key)), []byte(info.keyID))
}
