package overlay

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha512"
	"encoding/base32"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/sha3"
)

const torSecretKeyHeader = "== ed25519v1-secret: type0 ==\x00\x00\x00"
const torPublicKeyHeader = "== ed25519v1-public: type0 ==\x00\x00\x00"

type VanityProgress struct {
	State          string   `json:"state"`
	Prefix         string   `json:"prefix,omitempty"`
	Workers        int      `json:"workers,omitempty"`
	Attempts       uint64   `json:"attempts,omitempty"`
	Rate           float64  `json:"rate,omitempty"`
	ElapsedSeconds float64  `json:"elapsed_seconds,omitempty"`
	Candidates     []string `json:"candidates,omitempty"`
}

type KeyApplyError struct {
	Err error
}

func (err *KeyApplyError) Error() string { return err.Err.Error() }

func (err *KeyApplyError) Unwrap() error { return err.Err }

type vanitySearch struct {
	ctx        context.Context
	cancel     context.CancelFunc
	prefix     string
	workers    int
	started    time.Time
	attempts   atomic.Uint64
	mu         sync.Mutex
	candidates map[string]struct{}
}

// StartVanity starts a single background search for v3 onion addresses.
func (tm *TorManager) StartVanity(prefix string, workers int) (VanityProgress, error) {
	prefix = strings.TrimSpace(prefix)
	if len(prefix) > 6 {
		return VanityProgress{}, errors.New("prefixes over 6 characters require an external GPU-capable tool such as mkp224o; import the resulting keys")
	}
	if len(prefix) < 1 || strings.Trim(prefix, "abcdefghijklmnopqrstuvwxyz234567") != "" {
		return VanityProgress{}, errors.New("prefix must contain 1 to 6 lowercase base32 characters")
	}
	if workers == 0 {
		workers = runtime.NumCPU() - 1
		if workers < 1 {
			workers = 1
		}
	}
	if workers < 1 || workers > runtime.NumCPU() {
		return VanityProgress{}, fmt.Errorf("workers must be between 1 and %d", runtime.NumCPU())
	}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return VanityProgress{}, errors.New("tor manager is closed")
	}
	if tm.vanity != nil {
		progress := tm.vanity.progress()
		tm.mu.Unlock()
		return progress, fmt.Errorf("vanity search already running for prefix %q", progress.Prefix)
	}
	ctx, cancel := context.WithCancel(tm.ctx)
	search := &vanitySearch{ctx: ctx, cancel: cancel, prefix: prefix, workers: workers, started: time.Now(), candidates: make(map[string]struct{})}
	tm.vanity = search
	tm.mu.Unlock()
	for worker := 0; worker < workers; worker++ {
		go tm.runVanityWorker(search)
	}
	return search.progress(), nil
}

// StopVanity cancels a search and returns the candidates retained on disk.
func (tm *TorManager) StopVanity() (bool, []string) {
	tm.mu.Lock()
	search := tm.vanity
	if search != nil {
		tm.vanity = nil
		search.cancel()
	}
	tm.mu.Unlock()
	return search != nil, tm.VanityCandidates()
}

// VanityStatus returns search progress, including candidates retained on disk.
func (tm *TorManager) VanityStatus() VanityProgress {
	tm.mu.RLock()
	search := tm.vanity
	tm.mu.RUnlock()
	if search == nil {
		candidates := tm.VanityCandidates()
		if len(candidates) > 0 {
			return VanityProgress{State: "found", Candidates: candidates}
		}
		return VanityProgress{State: "idle"}
	}
	return search.progress()
}

func (tm *TorManager) runVanityWorker(search *vanitySearch) {
	for {
		select {
		case <-search.ctx.Done():
			return
		default:
		}
		_, privateKey, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return
		}
		address, secretFile, publicFile, err := torKeyFiles(privateKey)
		if err != nil {
			return
		}
		search.attempts.Add(1)
		if !strings.HasPrefix(address, search.prefix) {
			continue
		}
		if err := tm.storeVanityCandidate(address, secretFile, publicFile); err != nil {
			continue
		}
		search.mu.Lock()
		search.candidates[address] = struct{}{}
		search.mu.Unlock()
	}
}

func (search *vanitySearch) progress() VanityProgress {
	elapsed := time.Since(search.started).Seconds()
	attempts := search.attempts.Load()
	search.mu.Lock()
	candidates := make([]string, 0, len(search.candidates))
	for address := range search.candidates {
		candidates = append(candidates, address)
	}
	search.mu.Unlock()
	state := "running"
	if len(candidates) > 0 {
		state = "found"
	}
	if elapsed <= 0 {
		elapsed = 0.001
	}
	return VanityProgress{State: state, Prefix: search.prefix, Workers: search.workers, Attempts: attempts, Rate: float64(attempts) / elapsed, ElapsedSeconds: elapsed, Candidates: candidates}
}

func (tm *TorManager) VanityCandidates() []string {
	root := filepath.Join(tm.dirs.Data, "tor", "vanity")
	entries, err := os.ReadDir(root)
	if err != nil {
		return []string{}
	}
	candidates := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() && torOnionPattern.MatchString(entry.Name()+".onion") {
			candidates = append(candidates, entry.Name()+".onion")
		}
	}
	return candidates
}

// ApplyVanity swaps a retained candidate into the live Tor identity.
func (tm *TorManager) ApplyVanity(address string) (string, error) {
	candidates := tm.VanityCandidates()
	matches := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if address == "" || strings.HasPrefix(strings.TrimSuffix(candidate, ".onion"), strings.TrimSuffix(address, ".onion")) {
			matches = append(matches, candidate)
		}
	}
	if len(matches) == 0 {
		return "", os.ErrNotExist
	}
	if len(matches) > 1 {
		return "", fmt.Errorf("address prefix is ambiguous: %s", strings.Join(matches, ", "))
	}
	return tm.applyKeyDirectory(filepath.Join(tm.dirs.Data, "tor", "vanity", strings.TrimSuffix(matches[0], ".onion")), matches[0], true)
}

// ImportKeys installs a Tor v3 identity from a directory in Tor key-file format.
func (tm *TorManager) ImportKeys(directory string) (string, error) {
	if !filepath.IsAbs(directory) {
		return "", errors.New("key directory path must be absolute")
	}
	return tm.applyKeyDirectory(directory, "", false)
}

func (tm *TorManager) applyKeyDirectory(directory, expectedAddress string, removeAfter bool) (string, error) {
	info, err := os.Lstat(directory)
	if err != nil {
		return "", err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return "", errors.New("key path must be a directory")
	}
	secretFile, err := os.ReadFile(filepath.Join(directory, "hs_ed25519_secret_key"))
	if err != nil {
		return "", fmt.Errorf("read Tor secret key: %w", err)
	}
	if len(secretFile) != len(torSecretKeyHeader)+64 || string(secretFile[:len(torSecretKeyHeader)]) != torSecretKeyHeader {
		return "", errors.New("tor secret key is malformed")
	}
	publicFile, err := os.ReadFile(filepath.Join(directory, "hs_ed25519_public_key"))
	if err != nil {
		return "", fmt.Errorf("read Tor public key: %w", err)
	}
	if len(publicFile) != len(torPublicKeyHeader)+ed25519.PublicKeySize || string(publicFile[:len(torPublicKeyHeader)]) != torPublicKeyHeader {
		return "", errors.New("tor public key is malformed")
	}
	hostnameBytes, err := os.ReadFile(filepath.Join(directory, "hostname"))
	if err != nil {
		return "", fmt.Errorf("read Tor hostname: %w", err)
	}
	address := strings.TrimSpace(string(hostnameBytes))
	if !torOnionPattern.MatchString(address) || (expectedAddress != "" && address != expectedAddress) {
		return "", errors.New("tor hostname does not match a valid v3 onion address")
	}
	if err := verifyTorKeyPair(secretFile[len(torSecretKeyHeader):], publicFile[len(torPublicKeyHeader):]); err != nil {
		return "", err
	}
	if addressForPublic(publicFile[len(torPublicKeyHeader):]) != address {
		return "", errors.New("tor public key does not match hostname")
	}
	previous := tm.OnionAddress()
	actual, err := tm.ApplyKeyFiles(secretFile, publicFile, hostnameBytes)
	if err != nil {
		return "", &KeyApplyError{Err: err}
	}
	if actual != address {
		return "", &KeyApplyError{Err: fmt.Errorf("tor published hostname %q does not match imported address %q (previous address %q)", actual, address, previous)}
	}
	if removeAfter {
		if err := os.RemoveAll(directory); err != nil {
			return "", fmt.Errorf("remove applied candidate: %w", err)
		}
	}
	return actual, nil
}

func verifyTorKeyPair(secret, public []byte) error {
	if len(secret) != 64 || len(public) != ed25519.PublicKeySize {
		return errors.New("tor key pair has invalid lengths")
	}
	return nil
}

func (tm *TorManager) storeVanityCandidate(address string, secretFile, publicFile []byte) error {
	name := strings.TrimSuffix(address, ".onion")
	root := filepath.Join(tm.dirs.Data, "tor", "vanity")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	if err := os.Chmod(root, 0700); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(root, ".candidate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0700); err != nil {
		return err
	}
	for filename, contents := range map[string][]byte{
		"hs_ed25519_secret_key": secretFile,
		"hs_ed25519_public_key": publicFile,
		"hostname":              []byte(address + "\n"),
	} {
		if err := writePrivateFile(filepath.Join(tmp, filename), contents); err != nil {
			return err
		}
	}
	if err := os.Rename(tmp, filepath.Join(root, name)); err != nil {
		return err
	}
	return nil
}

func torKeyFiles(privateKey ed25519.PrivateKey) (string, []byte, []byte, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return "", nil, nil, errors.New("invalid Ed25519 private key")
	}
	seed := privateKey.Seed()
	expanded := sha512.Sum512(seed)
	expanded[0] &= 248
	expanded[31] &= 63
	expanded[31] |= 64
	publicKey := privateKey.Public().(ed25519.PublicKey)
	address := addressForPublic(publicKey)
	secretFile := append([]byte(torSecretKeyHeader), expanded[:]...)
	publicFile := append([]byte(torPublicKeyHeader), publicKey...)
	return address, secretFile, publicFile, nil
}

func addressForPublic(publicKey []byte) string {
	version := []byte{3}
	checksumInput := append([]byte(".onion checksum"), publicKey...)
	checksumInput = append(checksumInput, version...)
	checksum := sha3.Sum256(checksumInput)
	encoded := make([]byte, 0, 35)
	encoded = append(encoded, publicKey...)
	encoded = append(encoded, checksum[:2]...)
	encoded = append(encoded, version...)
	return strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(encoded)) + ".onion"
}
