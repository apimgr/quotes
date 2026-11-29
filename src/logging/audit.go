package logging

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const zeroHash = "0000000000000000000000000000000000000000000000000000000000000000"

var ulidPattern = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)

func hashLine(line string) string {
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:])
}

func (l *Logger) writeAnchor(hash string) error {
	path := filepath.Join(l.config.Directory, "audit.anchor")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(hash+"\n"), 0600); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func readAnchor(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "audit.anchor"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func (l *Logger) verifyAuditChain(file *logFile) error {
	f, err := os.Open(file.path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4096), 4*1024*1024)
	first := true
	prev := zeroHash
	lineNo := 0
	for scanner.Scan() {
		lineNo++
		raw := scanner.Text()
		var record AuditRecord
		if err := json.Unmarshal([]byte(raw), &record); err != nil {
			l.setAuditBroken("anchor_mismatch", lineNo)
			prev = hashLine(raw)
			first = false
			continue
		}
		if first {
			anchor := readAnchor(l.config.Directory)
			if anchor == "" && record.Prev != zeroHash {
				l.setAuditBroken("anchor_missing", lineNo)
			}
			if anchor != "" && record.Prev != anchor {
				l.setAuditBroken("anchor_mismatch", lineNo)
			}
		} else if record.Prev != prev {
			l.setAuditBroken("anchor_mismatch", lineNo)
		}
		prev = hashLine(raw)
		first = false
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if first {
		l.auditPrev = readAnchor(l.config.Directory)
		if l.auditPrev == "" {
			l.auditPrev = zeroHash
			l.auditReset = true
		}
	} else {
		l.auditPrev = prev
	}
	return nil
}

func (l *Logger) setAuditBroken(reason string, line int) {
	if !l.auditBroken {
		l.auditBroken = true
		l.auditReason = reason
		l.auditLine = line
	}
}

// Audit appends a structured, hash-chained JSONL security event.
func (l *Logger) Audit(record AuditRecord) error {
	if l == nil {
		return nil
	}
	if record.Event == "" || record.Category == "" || record.Actor.Type == "" {
		return fmt.Errorf("audit event, category and actor type are required")
	}
	if record.Result != "success" && record.Result != "failure" {
		return fmt.Errorf("invalid audit result %q", record.Result)
	}
	if record.Severity != "info" && record.Severity != "warn" && record.Severity != "error" && record.Severity != "critical" {
		return fmt.Errorf("invalid audit severity %q", record.Severity)
	}
	if record.Time == "" {
		record.Time = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	} else {
		parsed, err := time.Parse(time.RFC3339Nano, record.Time)
		if err != nil {
			return fmt.Errorf("invalid audit timestamp: %w", err)
		}
		record.Time = parsed.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	if record.ID == "" {
		record.ID = ulid()
	} else if !ulidPattern.MatchString(record.ID) {
		return fmt.Errorf("invalid audit ULID %q", record.ID)
	}
	if record.Details == nil {
		record.Details = make(map[string]any)
	}
	record.Details["audit_id"] = record.ID
	if record.Reason != "" {
		record.Reason = sanitize(emailPattern.ReplaceAllStringFunc(record.Reason, maskEmail))
	}
	if record.Details != nil {
		encoded, err := json.Marshal(record.Details)
		if err != nil {
			return err
		}
		var decoded map[string]any
		if err = json.Unmarshal(encoded, &decoded); err != nil {
			return err
		}
		record.Details = sanitizeMap(decoded, true)
	}
	l.mu.Lock()
	if l.files[KindAudit] == nil {
		l.mu.Unlock()
		return nil
	}
	if l.auditPrev == "" {
		l.auditPrev = zeroHash
	}
	record.Prev = l.auditPrev
	data, err := json.Marshal(record)
	if err != nil {
		l.mu.Unlock()
		return err
	}
	line := string(data)
	if err = l.writeLocked(KindAudit, line); err != nil {
		l.mu.Unlock()
		return err
	}
	l.mu.Unlock()
	if err := mirrorAudit(record); err != nil {
		_ = l.Audit(AuditRecord{Event: "audit.mirror_failed", Category: "security", Severity: "warn", Actor: Actor{Type: "system"}, Details: map[string]any{"audit_id": record.ID, "table": "audit_log"}, Result: "failure"})
	}
	return nil
}

// ulid returns a sortable 26-character ULID using the standard 48-bit
// millisecond timestamp and 80 bits of cryptographic randomness.
func ulid() string {
	var raw [16]byte
	ms := uint64(time.Now().UnixMilli())
	for i := 5; i >= 0; i-- {
		raw[i] = byte(ms)
		ms >>= 8
	}
	if _, err := rand.Read(raw[6:]); err != nil {
		seed := sha256.Sum256([]byte(fmt.Sprintf("%d", time.Now().UnixNano())))
		copy(raw[6:], seed[:10])
	}
	const alphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	var out [26]byte
	for digit := 0; digit < 26; digit++ {
		var value byte
		for bit := 0; bit < 5; bit++ {
			streamBit := digit*5 + bit - 2
			value <<= 1
			if streamBit >= 0 && streamBit < 128 {
				value |= (raw[streamBit/8] >> uint(7-streamBit%8)) & 1
			}
		}
		out[digit] = alphabet[value]
	}
	return string(out[:])
}

// NewAuditID returns a sortable ULID suitable for an audit record shared with
// a queryable database mirror.
func NewAuditID() string { return ulid() }
