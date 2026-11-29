package overlay

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	samMinVersion = "3.1"
	samMaxVersion = "3.3"
)

// I2PAddress derives the b32 address from a SAM PRIV key without contacting a router.
func I2PAddress(priv string) (string, error) {
	priv = strings.TrimSpace(priv)
	if !strings.HasPrefix(priv, "PRIV=") {
		return "", errors.New("I2P key must begin with PRIV=")
	}
	key, err := decodeI2PBase64(strings.TrimPrefix(priv, "PRIV="))
	if err != nil {
		return "", fmt.Errorf("decode I2P destination key: %w", err)
	}
	if len(key) < 387 {
		return "", errors.New("I2P destination key is truncated")
	}
	certificateLength := int(binary.BigEndian.Uint16(key[385:387]))
	destinationLength := 387 + certificateLength
	if destinationLength > len(key) {
		return "", errors.New("I2P destination certificate is truncated")
	}
	digest := sha256.Sum256(key[:destinationLength])
	address := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(digest[:]))
	return address + ".b32.i2p", nil
}

func decodeI2PBase64(value string) ([]byte, error) {
	value = strings.NewReplacer("-", "+", "~", "/").Replace(value)
	if remainder := len(value) % 4; remainder != 0 {
		value += strings.Repeat("=", 4-remainder)
	}
	return base64.StdEncoding.DecodeString(value)
}

func encodeI2PBase64(value []byte) string {
	return strings.NewReplacer("+", "-", "/", "~").Replace(base64.StdEncoding.EncodeToString(value))
}

// SAMSite keeps both SAM sockets open because closing either one tears down its role.
type SAMSite struct {
	Address string
	control net.Conn
	forward net.Conn
}

// StartSAMSite creates a persistent SAM destination and enables silent forwarding.
func StartSAMSite(ctx context.Context, address, keyPath string, backendPort, signatureType, inboundLength, outboundLength, inboundQuantity, outboundQuantity int, timeout time.Duration) (*SAMSite, error) {
	if backendPort < 1 || backendPort > 65535 {
		return nil, errors.New("I2P backend port is invalid")
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	if err := os.MkdirAll(filepath.Dir(keyPath), 0700); err != nil {
		return nil, fmt.Errorf("create I2P key directory: %w", err)
	}
	if err := os.Chmod(filepath.Dir(keyPath), 0700); err != nil {
		return nil, fmt.Errorf("secure I2P key directory: %w", err)
	}
	if signatureType <= 0 {
		signatureType = 7
	}
	if timeout > 10*time.Minute {
		timeout = 10 * time.Minute
	}
	priv, err := loadOrCreateI2PKey(ctx, address, keyPath, signatureType, timeout)
	if err != nil {
		return nil, err
	}
	destination, err := I2PAddress(priv)
	if err != nil {
		return nil, err
	}
	control, reader, err := samConnect(ctx, address, timeout)
	if err != nil {
		return nil, err
	}
	controlOK := false
	defer func() {
		if !controlOK {
			_ = control.Close()
		}
	}()
	sessionID := fmt.Sprintf("site-%d", os.Getpid())
	var line string
	for attempt := 0; attempt < 2; attempt++ {
		command := fmt.Sprintf("SESSION CREATE STYLE=STREAM ID=%s DESTINATION=%s i2cp.leaseSetEncType=4 inbound.length=%d outbound.length=%d inbound.quantity=%d outbound.quantity=%d", sessionID, strings.TrimPrefix(priv, "PRIV="), clamp(inboundLength, 0, 7, 3), clamp(outboundLength, 0, 7, 3), clamp(inboundQuantity, 1, 16, 5), clamp(outboundQuantity, 1, 16, 5))
		line, err = samCommand(control, reader, command, timeout)
		if err != nil {
			return nil, fmt.Errorf("I2P SESSION CREATE failed: %w", err)
		}
		if strings.Contains(line, "RESULT=DUPLICATED_ID") && attempt == 0 {
			sessionID += "-1"
			continue
		}
		break
	}
	if !strings.Contains(line, "RESULT=OK") {
		return nil, fmt.Errorf("I2P SESSION CREATE returned %s", samResult(line))
	}
	forward, forwardReader, err := samConnect(ctx, address, timeout)
	if err != nil {
		return nil, err
	}
	forwardOK := false
	defer func() {
		if !forwardOK {
			_ = forward.Close()
		}
	}()
	line, err = samCommand(forward, forwardReader, fmt.Sprintf("STREAM FORWARD ID=%s PORT=%d HOST=127.0.0.1 SILENT=true", sessionID, backendPort), timeout)
	if err != nil {
		return nil, fmt.Errorf("I2P STREAM FORWARD failed: %w", err)
	}
	if !strings.Contains(line, "RESULT=OK") {
		return nil, fmt.Errorf("I2P STREAM FORWARD returned %s", samResult(line))
	}
	controlOK, forwardOK = true, true
	return &SAMSite{Address: destination, control: control, forward: forward}, nil
}

// Close releases the forwarding socket before its control session.
func (s *SAMSite) Close() error {
	if s == nil {
		return nil
	}
	var first error
	if s.forward != nil {
		first = s.forward.Close()
	}
	if s.control != nil {
		if err := s.control.Close(); first == nil {
			first = err
		}
	}
	return first
}

func samConnect(ctx context.Context, address string, timeout time.Duration) (net.Conn, *bufio.Reader, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to I2P SAM bridge: %w", err)
	}
	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	reader := bufio.NewReader(conn)
	if _, err := io.WriteString(conn, "HELLO VERSION MIN="+samMinVersion+" MAX="+samMaxVersion+"\n"); err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("I2P SAM HELLO write: %w", err)
	}
	reply, err := reader.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("I2P SAM HELLO read: %w", err)
	}
	if !strings.Contains(reply, "RESULT=OK") {
		_ = conn.Close()
		return nil, nil, fmt.Errorf("I2P SAM HELLO rejected: %s", samResult(reply))
	}
	return conn, reader, nil
}

func samCommand(conn net.Conn, reader *bufio.Reader, command string, timeout time.Duration) (string, error) {
	_ = conn.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(conn, command+"\n"); err != nil {
		return "", fmt.Errorf("write command: %w", err)
	}
	line, err := reader.ReadString('\n')
	if err != nil {
		return "", fmt.Errorf("read reply: %w", err)
	}
	return strings.TrimSpace(line), nil
}

func loadOrCreateI2PKey(ctx context.Context, address, keyPath string, signatureType int, timeout time.Duration) (string, error) {
	if _, err := os.Stat(keyPath); err == nil {
		if err := os.Chmod(keyPath, 0600); err != nil {
			return "", fmt.Errorf("secure I2P key file %s: %w", keyPath, err)
		}
		data, err := os.ReadFile(keyPath)
		if err != nil {
			return "", fmt.Errorf("read I2P key file %s: %w", keyPath, err)
		}
		priv := strings.TrimSpace(string(data))
		if _, err := I2PAddress(priv); err != nil {
			return "", fmt.Errorf("invalid I2P key file %s: %w", keyPath, err)
		}
		return priv, nil
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat I2P key file %s: %w", keyPath, err)
	}
	conn, reader, err := samConnect(ctx, address, timeout)
	if err != nil {
		return "", err
	}
	defer func() { _ = conn.Close() }()
	line, err := samCommand(conn, reader, fmt.Sprintf("DEST GENERATE SIGNATURE_TYPE=%d", signatureType), timeout)
	if err != nil {
		return "", fmt.Errorf("I2P DEST GENERATE failed: %w", err)
	}
	fields := strings.Fields(line)
	var priv string
	for _, field := range fields {
		if strings.HasPrefix(field, "PRIV=") {
			priv = field
			break
		}
	}
	if priv == "" {
		return "", errors.New("I2P DEST GENERATE did not return a private key")
	}
	if _, err := I2PAddress(priv); err != nil {
		return "", fmt.Errorf("I2P DEST GENERATE returned an invalid key: %w", err)
	}
	if err := writePrivateAtomic(keyPath, priv+"\n"); err != nil {
		return "", err
	}
	return priv, nil
}

func writePrivateAtomic(path, contents string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".i2p-key-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary I2P key: %w", err)
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := io.WriteString(tmp, contents); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("persist I2P key: %w", err)
	}
	return nil
}

func clamp(value, min, max, fallback int) int {
	if value < min || value > max {
		return fallback
	}
	return value
}

func samResult(line string) string {
	parts := strings.Fields(line)
	if len(parts) == 0 {
		return "empty response"
	}
	for _, part := range parts {
		if strings.HasPrefix(part, "RESULT=") {
			return strings.TrimPrefix(part, "RESULT=")
		}
	}
	return parts[0]
}
