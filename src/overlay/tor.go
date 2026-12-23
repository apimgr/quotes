package overlay

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apimgr/quotes/src/config"
	"github.com/apimgr/quotes/src/httpclient"
	"github.com/apimgr/quotes/src/paths"
	"github.com/cretz/bine/control"
	"github.com/pires/go-proxyproto"
	"golang.org/x/net/proxy"
)

var (
	torControlPortPattern = regexp.MustCompile(`^PORT=127\.0\.0\.1:([1-9][0-9]{0,4})\n$`)
	torOnionPattern       = regexp.MustCompile(`^[a-z2-7]{56}\.onion$`)
)

// TorStatus is a point-in-time view of the managed Tor hidden service.
type TorStatus struct {
	Enabled            bool   `json:"enabled"`
	Running            bool   `json:"running"`
	PID                int    `json:"pid,omitempty"`
	Version            string `json:"version,omitempty"`
	CircuitEstablished bool   `json:"circuit_established"`
	State              string `json:"state"`
	Status             string `json:"status"`
	Hostname           string `json:"hostname,omitempty"`
	BackendPort        int    `json:"backend_port,omitempty"`
}

// TorManager owns the external Tor process and its hidden-service backend.
// Start is non-blocking; BackendListener exposes the separate loopback HTTP
// listener that the server must serve with its normal application handler.
type TorManager struct {
	mu       sync.RWMutex
	config   config.TorConfig
	ctx      context.Context
	cancel   context.CancelFunc
	dirs     paths.Directories
	service  *TorService
	listener net.Listener
	status   TorStatus
	vanity   *vanitySearch
	closed   bool
}

// TorService is the running Tor process, control connection, and backend.
type TorService struct {
	cmd          *exec.Cmd
	ctrl         *control.Conn
	listener     net.Listener
	onionAddress string
	backendPort  int
	dialer       proxy.ContextDialer
	events       chan control.Event
	done         chan struct{}
	closeOnce    sync.Once
}

// ProcessID returns the managed Tor process ID when it is running.
func (service *TorService) ProcessID() int {
	if service == nil || service.cmd == nil || service.cmd.Process == nil {
		return 0
	}
	return service.cmd.Process.Pid
}

// NewTorManager creates an app-scoped Tor manager using the configured paths.
func NewTorManager(ctx context.Context, cfg config.TorConfig) *TorManager {
	if ctx == nil {
		ctx = context.Background()
	}
	managerCtx, cancel := context.WithCancel(ctx)
	return &TorManager{config: cfg, ctx: managerCtx, cancel: cancel, dirs: paths.GetDirectories(), status: TorStatus{State: "disabled", Status: "Tor binary not found"}}
}

// TorInstalled reports whether the configured or auto-detected Tor executable is available.
func TorInstalled(binary string) bool {
	_, err := resolveTorBinary(binary)
	return err == nil
}

// ValidateTorConfig checks the Tor executable and, when present, its generated
// torrc without starting a Tor process.
func ValidateTorConfig(binary, torrcPath string) []TorConfigError {
	resolved, err := resolveTorBinary(binary)
	if err != nil {
		return []TorConfigError{{Field: "binary", Message: err.Error()}}
	}
	if _, err := os.Stat(torrcPath); errors.Is(err, os.ErrNotExist) {
		return []TorConfigError{}
	} else if err != nil {
		return []TorConfigError{{Field: "torrc", Message: err.Error()}}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, resolved, "--verify-config", "-f", torrcPath).CombinedOutput()
	if err != nil {
		message := strings.TrimSpace(string(output))
		if message == "" {
			message = err.Error()
		}
		return []TorConfigError{{Field: "torrc", Message: message}}
	}
	return []TorConfigError{}
}

type TorConfigError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Start returns immediately and performs Tor discovery/bootstrap in a goroutine.
// A missing binary is an ordinary disabled state and does not allocate a port.
func (tm *TorManager) Start() error {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return errors.New("tor manager is closed")
	}
	if tm.status.State == "starting" || tm.status.Running {
		tm.mu.Unlock()
		return nil
	}
	_, err := resolveTorBinary(tm.config.Binary)
	if errors.Is(err, errTorNotFound) {
		tm.status = TorStatus{State: "disabled", Status: "Tor binary not found"}
		tm.mu.Unlock()
		log.Printf("INFO: Tor binary not found, hidden service disabled")
		return nil
	}
	tm.status = TorStatus{Enabled: true, State: "starting", Status: "Starting Tor"}
	tm.mu.Unlock()
	log.Printf("INFO: Starting Tor hidden service...")
	go tm.startBackground()
	return nil
}

func (tm *TorManager) startBackground() {
	service, err := tm.startService(tm.ctx, tm.config)
	if err != nil {
		state := "unavailable"
		if errors.Is(err, errTorNotFound) {
			state = "disabled"
		}
		tm.mu.Lock()
		tm.listener = nil
		tm.status = TorStatus{State: state, Status: err.Error()}
		tm.mu.Unlock()
		if errors.Is(err, errTorNotFound) {
			log.Printf("INFO: Tor binary not found, hidden service disabled")
		} else if state != "disabled" {
			log.Printf("WARN: Tor hidden service unavailable: %v", err)
		}
		return
	}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		_ = service.Close()
		return
	}
	tm.service = service
	tm.status = TorStatus{Enabled: true, Running: true, PID: service.ProcessID(), Version: torBinaryVersion(tm.config.Binary), State: "healthy", Status: "Tor hidden service is healthy", Hostname: service.OnionAddress(), BackendPort: service.backendPort}
	tm.mu.Unlock()
	log.Printf("INFO: Tor hidden service: %s", service.OnionAddress())
	go tm.monitor(service)
}

func (tm *TorManager) monitor(service *TorService) {
	select {
	case <-tm.ctx.Done():
		return
	case <-service.done:
	}
	tm.mu.Lock()
	if tm.closed || tm.service != service {
		tm.mu.Unlock()
		return
	}
	tm.service = nil
	tm.listener = nil
	tm.status = TorStatus{Enabled: true, State: "unavailable", Status: "Tor process exited"}
	tm.mu.Unlock()
	_ = service.Close()
	log.Printf("WARN: Tor process exited; restarting hidden service")
	time.AfterFunc(2*time.Second, func() {
		tm.mu.RLock()
		closed := tm.closed
		tm.mu.RUnlock()
		if !closed {
			_ = tm.Start()
		}
	})
}

// Status returns a copy of the current Tor status.
func (tm *TorManager) Status() TorStatus {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.status
}

// BackendListener returns the dedicated PROXY-protocol listener once Tor has
// been discovered and its startup has reached the listener allocation stage.
func (tm *TorManager) BackendListener() net.Listener {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	return tm.listener
}

// OnionAddress returns the active v3 onion hostname, or an empty string.
func (tm *TorManager) OnionAddress() string {
	tm.mu.RLock()
	defer tm.mu.RUnlock()
	if tm.service == nil {
		return ""
	}
	return tm.service.OnionAddress()
}

// Restart stops the current process and starts a replacement asynchronously.
func (tm *TorManager) Restart() error {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return errors.New("tor manager is closed")
	}
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	tm.status = TorStatus{Enabled: true, State: "starting", Status: "Restarting Tor"}
	tm.mu.Unlock()
	if service != nil {
		_ = service.Close()
	} else if listener != nil {
		_ = listener.Close()
	}
	go tm.startBackground()
	return nil
}

// RestartAndWait replaces Tor and returns only after startup succeeds or fails.
func (tm *TorManager) RestartAndWait() error {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return errors.New("tor manager is closed")
	}
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	tm.status = TorStatus{Enabled: true, State: "starting", Status: "Restarting Tor"}
	tm.mu.Unlock()
	if service != nil {
		if err := service.Close(); err != nil {
			return err
		}
	} else if listener != nil {
		_ = listener.Close()
	}
	return tm.startAndWait()
}

// UpdateConfig replaces the effective configuration and restarts Tor.
func (tm *TorManager) UpdateConfig(cfg config.TorConfig) error {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return errors.New("tor manager is closed")
	}
	tm.config = cfg
	tm.mu.Unlock()
	return tm.Restart()
}

// RegenerateAddress removes the persisted v3 service identity and restarts Tor.
func (tm *TorManager) RegenerateAddress() (string, error) {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return "", errors.New("tor manager is closed")
	}
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	keyDir := filepath.Join(tm.dirs.Data, "tor", "site")
	tm.mu.Unlock()
	if service != nil {
		if err := service.Close(); err != nil {
			return "", err
		}
	} else if listener != nil {
		_ = listener.Close()
	}
	if err := os.RemoveAll(keyDir); err != nil {
		return "", fmt.Errorf("remove Tor service identity: %w", err)
	}
	if err := tm.startAndWait(); err != nil {
		return "", err
	}
	return tm.OnionAddress(), nil
}

// ApplyKeys installs Tor's v3 hs_ed25519_secret_key and restarts the service.
func (tm *TorManager) ApplyKeys(privateKey []byte) (string, error) {
	if len(privateKey) == 0 {
		return "", errors.New("tor private key is empty")
	}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return "", errors.New("tor manager is closed")
	}
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	keyDir := filepath.Join(tm.dirs.Data, "tor", "site")
	tm.mu.Unlock()
	if service != nil {
		if err := service.Close(); err != nil {
			return "", err
		}
	} else if listener != nil {
		_ = listener.Close()
	}
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		return "", fmt.Errorf("create Tor identity directory: %w", err)
	}
	if err := os.Chmod(keyDir, 0700); err != nil {
		return "", fmt.Errorf("secure Tor identity directory: %w", err)
	}
	keyPath := filepath.Join(keyDir, "hs_ed25519_secret_key")
	if err := writePrivateFile(keyPath, privateKey); err != nil {
		return "", err
	}
	if err := tm.startAndWait(); err != nil {
		return "", err
	}
	return tm.OnionAddress(), nil
}

// ApplyKeyFiles installs an existing Tor v3 identity without deriving or
// regenerating any of its key files.
func (tm *TorManager) ApplyKeyFiles(secret, public, hostname []byte) (string, error) {
	if len(secret) == 0 || len(public) == 0 || len(strings.TrimSpace(string(hostname))) == 0 {
		return "", errors.New("tor identity files are incomplete")
	}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return "", errors.New("tor manager is closed")
	}
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	keyDir := filepath.Join(tm.dirs.Data, "tor", "site")
	tm.mu.Unlock()
	if service != nil {
		if err := service.Close(); err != nil {
			return "", err
		}
	} else if listener != nil {
		_ = listener.Close()
	}
	if err := os.RemoveAll(keyDir); err != nil {
		return "", fmt.Errorf("remove previous Tor identity: %w", err)
	}
	if err := os.MkdirAll(keyDir, 0700); err != nil {
		return "", fmt.Errorf("create Tor identity directory: %w", err)
	}
	if err := os.Chmod(keyDir, 0700); err != nil {
		return "", fmt.Errorf("secure Tor identity directory: %w", err)
	}
	for name, contents := range map[string][]byte{
		"hs_ed25519_secret_key": secret,
		"hs_ed25519_public_key": public,
		"hostname":              hostname,
	} {
		if err := writePrivateFile(filepath.Join(keyDir, name), contents); err != nil {
			return "", fmt.Errorf("install Tor identity file %s: %w", name, err)
		}
	}
	if err := tm.startAndWait(); err != nil {
		return "", err
	}
	return tm.OnionAddress(), nil
}

func (tm *TorManager) startAndWait() error {
	done := make(chan error, 1)
	go func() { done <- tm.startServiceAndStore() }()
	select {
	case err := <-done:
		return err
	case <-tm.ctx.Done():
		return tm.ctx.Err()
	}
}

func (tm *TorManager) startServiceAndStore() error {
	service, err := tm.startService(tm.ctx, tm.config)
	if err != nil {
		tm.mu.Lock()
		tm.listener = nil
		tm.status = TorStatus{State: "unavailable", Status: err.Error()}
		tm.mu.Unlock()
		return err
	}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return service.Close()
	}
	tm.service = service
	tm.status = TorStatus{Enabled: true, Running: true, PID: service.ProcessID(), Version: torBinaryVersion(tm.config.Binary), State: "healthy", Status: "Tor hidden service is healthy", Hostname: service.OnionAddress(), BackendPort: service.backendPort}
	tm.mu.Unlock()
	go tm.monitor(service)
	return nil
}

// GetHTTPClient returns an outbound HTTP client routed through Tor when
// requested and configured; otherwise it uses the direct network.
func (tm *TorManager) GetHTTPClient(useTor bool) *http.Client {
	client := &http.Client{Timeout: 30 * time.Second}
	if !useTor {
		return client
	}
	tm.mu.RLock()
	service := tm.service
	tm.mu.RUnlock()
	if service == nil || service.dialer == nil {
		return client
	}
	transport := httpclient.CloneDefaultTransport()
	transport.Proxy = nil
	transport.DialContext = service.dialer.DialContext
	client.Transport = httpclient.WrapServerTransport(transport)
	return client
}

// Close stops the manager and waits for its Tor child process to exit.
func (tm *TorManager) Close() error {
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		return nil
	}
	tm.closed = true
	tm.cancel()
	service := tm.service
	listener := tm.listener
	tm.service = nil
	tm.listener = nil
	tm.status = TorStatus{State: "disabled", Status: "Tor manager stopped"}
	tm.mu.Unlock()
	if service != nil {
		return service.Close()
	}
	if listener != nil {
		if err := listener.Close(); err != nil && !errors.Is(err, net.ErrClosed) {
			return err
		}
	}
	return nil
}

func (tm *TorManager) startService(ctx context.Context, cfg config.TorConfig) (*TorService, error) {
	return tm.startServiceAttempt(ctx, cfg, false)
}

func (tm *TorManager) startServiceAttempt(ctx context.Context, cfg config.TorConfig, authRetried bool) (*TorService, error) {
	binary, err := resolveTorBinary(cfg.Binary)
	if err != nil {
		return nil, err
	}
	configDir := filepath.Join(tm.dirs.Config, "tor")
	torDataDir := filepath.Join(tm.dirs.Data, "tor")
	hsDir := filepath.Join(torDataDir, "site")
	for _, dir := range []string{configDir, torDataDir, hsDir} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return nil, fmt.Errorf("create private Tor directory %q: %w", dir, err)
		}
		if err := os.Chmod(dir, 0700); err != nil {
			return nil, fmt.Errorf("secure private Tor directory %q: %w", dir, err)
		}
	}
	base, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("allocate dedicated Tor backend: %w", err)
	}
	backendPort := base.Addr().(*net.TCPAddr).Port
	listener := &proxyproto.Listener{Listener: base, ReadHeaderTimeout: 5 * time.Second}
	tm.mu.Lock()
	if tm.closed {
		tm.mu.Unlock()
		_ = listener.Close()
		return nil, errors.New("tor manager is closed")
	}
	tm.listener = listener
	tm.mu.Unlock()
	if cfg.VirtualPort < 1 || cfg.VirtualPort > 65535 {
		cfg.VirtualPort = 80
	}
	torrcPath := filepath.Join(configDir, "torrc")
	if err := writePrivateFile(torrcPath, []byte(renderTorrc(cfg, torDataDir, hsDir, backendPort, os.Getpid()))); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("write Tor configuration: %w", err)
	}
	controlFile := filepath.Join(torDataDir, "control_port")
	_ = os.Remove(controlFile)
	cmd := exec.Command(binary, "-f", torrcPath)
	var stderr cappedBuffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("start Tor binary %q: %w", binary, err)
	}
	service := &TorService{cmd: cmd, listener: listener, backendPort: backendPort, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(service.done) }()
	startup := boundedSeconds(cfg.StartupTimeout, 60, 10, 300)
	controlAddr, err := waitTorControlPort(ctx, service.done, controlFile, startup)
	if err != nil {
		_ = service.Close()
		return nil, fmt.Errorf("tor control port in %s: %w; stderr: %s", torrcPath, err, stderr.String())
	}
	service.ctrl, err = dialTorControl(ctx, controlAddr)
	if err != nil {
		_ = service.Close()
		if !authRetried && strings.Contains(strings.ToLower(err.Error()), "auth") {
			_ = os.Remove(filepath.Join(torDataDir, "control_auth_cookie"))
			return tm.startServiceAttempt(ctx, cfg, true)
		}
		return nil, fmt.Errorf("connect to Tor control port: %w; stderr: %s", err, stderr.String())
	}
	bootstrapCtx, cancel := context.WithTimeout(ctx, boundedSeconds(cfg.BootstrapTimeout, 180, 30, 600))
	defer cancel()
	service.dialer, service.events, err = bootstrapTor(bootstrapCtx, service.ctrl, cfg.UseNetwork)
	if err != nil {
		_ = service.Close()
		return nil, fmt.Errorf("tor bootstrap: %w; stderr: %s", err, stderr.String())
	}
	service.onionAddress, err = waitTorHostname(bootstrapCtx, filepath.Join(hsDir, "hostname"))
	if err != nil {
		_ = service.Close()
		return nil, fmt.Errorf("tor hidden-service hostname: %w", err)
	}
	go waitTorDescriptor(service.ctrl, service.events, service.done, func() {
		tm.mu.Lock()
		if tm.service == service {
			tm.status.CircuitEstablished = true
		}
		tm.mu.Unlock()
	})
	return service, nil
}

func resolveTorBinary(binary string) (string, error) {
	if binary != "" {
		resolved, err := exec.LookPath(binary)
		if err != nil {
			return "", fmt.Errorf("%w: configured Tor binary %q: %v", errTorNotFound, binary, err)
		}
		return resolved, nil
	}
	for _, candidate := range []string{"/usr/bin/tor", "/usr/sbin/tor", "/usr/local/bin/tor", "/opt/homebrew/bin/tor"} {
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate, nil
		}
	}
	if resolved, err := exec.LookPath("tor"); err == nil {
		return resolved, nil
	}
	return "", errTorNotFound
}

func torBinaryVersion(binary string) string {
	resolved, err := resolveTorBinary(binary)
	if err != nil {
		return "unknown"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	output, err := exec.CommandContext(ctx, resolved, "--version").Output()
	if err != nil {
		return "unknown"
	}
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) == "" {
		return "unknown"
	}
	return strings.TrimSpace(lines[0])
}

var errTorNotFound = errors.New("tor binary not found; hidden service disabled")

func renderTorrc(cfg config.TorConfig, dataDir, hsDir string, backendPort, ownerPID int) string {
	maxCircuits := clampTor(cfg.MaxCircuits, 1, 128, 32)
	circuitTimeout := clampTor(cfg.CircuitTimeout, 10, 300, 60)
	maxStreams := clampTor(cfg.MaxStreamsPerCircuit, 10, 500, 100)
	introPoints := clampTor(cfg.NumIntroPoints, 3, 10, 3)
	closeCircuit := 0
	if cfg.CloseCircuitOnStreamLimit {
		closeCircuit = 1
	}
	safeLogging := 1
	if !cfg.SafeLogging {
		safeLogging = 0
	}
	socks := "SocksPort 0"
	if cfg.UseNetwork {
		socks = "SocksPort 127.0.0.1:auto"
	}
	monthly := ""
	if value := strings.TrimSpace(cfg.MaxMonthlyBandwidth); value != "" && !strings.EqualFold(value, "unlimited") {
		monthly = "AccountingStart month 1 00:00\nAccountingMax " + torrcValue(value) + "\n"
	}
	return fmt.Sprintf("DataDirectory %s\nControlPort 127.0.0.1:auto\nControlPortWriteToFile %s\nCookieAuthentication 1\nDisableNetwork 1\n__OwningControllerProcess %d\n%s\nSafeLogging %d\nMaxCircuitDirtiness 600\nMaxClientCircuitsPending %d\nLearnCircuitBuildTimeout 0\nCircuitBuildTimeout %d\nBandwidthRate %s\nBandwidthBurst %s\n%sExitRelay 0\nExitPolicy reject *:*\nORPort 0\nDirPort 0\nVanguardsLiteEnabled 1\nHiddenServiceSingleHopMode 0\nFetchDirInfoEarly 1\nFetchDirInfoExtraEarly 1\nDisableDebuggerAttachment 1\nHiddenServiceDir %s\nHiddenServiceVersion 3\nHiddenServiceNumIntroductionPoints %d\nHiddenServiceMaxStreams %d\nHiddenServiceMaxStreamsCloseCircuit %d\nHiddenServicePort %d 127.0.0.1:%d\nHiddenServiceExportCircuitID haproxy\n",
		torrcPathValue(dataDir), torrcPathValue(filepath.Join(dataDir, "control_port")), ownerPID, socks, safeLogging, maxCircuits, circuitTimeout, torrcValue(defaultString(cfg.BandwidthRate, "1 MB")), torrcValue(defaultString(cfg.BandwidthBurst, "2 MB")), monthly, torrcPathValue(hsDir), introPoints, maxStreams, closeCircuit, defaultInt(cfg.VirtualPort, 80), backendPort)
}

func torrcValue(value string) string {
	return strings.ReplaceAll(strings.ReplaceAll(value, "\\", "\\\\"), "\n", "")
}
func torrcPathValue(value string) string {
	return `"` + strings.ReplaceAll(strings.ReplaceAll(torrcValue(value), `"`, `\"`), "\r", "") + `"`
}
func defaultString(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return value
}
func defaultInt(value, fallback int) int {
	if value <= 0 || value > 65535 {
		return fallback
	}
	return value
}
func clampTor(value, minimum, maximum, fallback int) int {
	if value < minimum || value > maximum {
		return fallback
	}
	return value
}
func boundedSeconds(value, fallback, minimum, maximum int) time.Duration {
	return time.Duration(clampTor(value, minimum, maximum, fallback)) * time.Second
}

func writePrivateFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tor-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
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
	return os.Rename(name, path)
}

func waitTorControlPort(ctx context.Context, processDone <-chan struct{}, path string, timeout time.Duration) (string, error) {
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-processDone:
			return "", errors.New("tor exited before opening its control port")
		default:
		}
		if data, err := os.ReadFile(path); err == nil {
			if match := torControlPortPattern.FindSubmatch(data); match != nil {
				port, err := strconv.Atoi(string(match[1]))
				if err == nil && port > 0 && port <= 65535 {
					return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-processDone:
			return "", errors.New("tor exited before opening its control port")
		case <-deadline.C:
			return "", fmt.Errorf("control_port was not ready after %s", timeout)
		case <-ticker.C:
		}
	}
}

func dialTorControl(ctx context.Context, address string) (*control.Conn, error) {
	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", address)
	if err != nil {
		return nil, err
	}
	ctrl := control.NewConn(textproto.NewConn(conn))
	if err := ctrl.Authenticate(""); err != nil {
		_ = ctrl.Close()
		return nil, err
	}
	return ctrl, nil
}

func bootstrapTor(ctx context.Context, ctrl *control.Conn, useNetwork bool) (proxy.ContextDialer, chan control.Event, error) {
	events := make(chan control.Event, 32)
	if err := ctrl.AddEventListener(events, control.EventCodeStatusClient, control.EventCodeHSDesc); err != nil {
		return nil, nil, err
	}
	if err := ctrl.SetConf(&control.KeyVal{Key: "DisableNetwork", Val: "0"}); err != nil {
		return nil, nil, err
	}
	if info, err := ctrl.GetInfo("status/bootstrap-phase"); err == nil && len(info) > 0 && strings.Contains(info[0].Val, "PROGRESS=100") {
		dialer, err := torSOCKSDialer(ctx, ctrl, useNetwork)
		return dialer, events, err
	}
	bootstrapped := false
	for !bootstrapped {
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case event := <-events:
			status, ok := event.(*control.StatusEvent)
			if !ok || status.Action != "BOOTSTRAP" {
				continue
			}
			progress, err := strconv.Atoi(status.Arguments["PROGRESS"])
			if err == nil && progress >= 100 {
				bootstrapped = true
			}
		case <-time.After(5 * time.Second):
			info, err := ctrl.GetInfo("status/bootstrap-phase")
			if err == nil && len(info) > 0 && strings.Contains(info[0].Val, "PROGRESS=100") {
				bootstrapped = true
			}
		}
	}
	dialer, err := torSOCKSDialer(ctx, ctrl, useNetwork)
	return dialer, events, err
}

func torSOCKSDialer(ctx context.Context, ctrl *control.Conn, enabled bool) (proxy.ContextDialer, error) {
	if !enabled {
		return nil, nil
	}
	info, err := ctrl.GetInfo("net/listeners/socks")
	if err != nil {
		return nil, fmt.Errorf("find Tor SOCKS listener: %w", err)
	}
	if len(info) == 0 {
		return nil, errors.New("tor did not report a SOCKS listener")
	}
	for _, address := range strings.Fields(info[0].Val) {
		if strings.HasPrefix(address, "127.0.0.1:") {
			dialer, err := proxy.SOCKS5("tcp", address, nil, proxy.Direct)
			if err != nil {
				return nil, err
			}
			contextDialer, ok := dialer.(proxy.ContextDialer)
			if !ok {
				return nil, errors.New("tor SOCKS dialer does not support contexts")
			}
			return contextDialer, nil
		}
	}
	return nil, errors.New("tor did not report a loopback SOCKS listener")
}

func waitTorHostname(ctx context.Context, path string) (string, error) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		if data, err := os.ReadFile(path); err == nil {
			value := strings.TrimSpace(string(data))
			if torOnionPattern.MatchString(value) {
				return value, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-ticker.C:
		}
	}
}

func waitTorDescriptor(ctrl *control.Conn, events chan control.Event, processDone <-chan struct{}, onUploaded func()) {
	defer func() { _ = ctrl.RemoveEventListener(events, control.EventCodeStatusClient, control.EventCodeHSDesc) }()
	timer := time.NewTimer(60 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-processDone:
			return
		case event := <-events:
			status, ok := event.(*control.HSDescEvent)
			if ok && status.Action == "UPLOADED" {
				if onUploaded != nil {
					onUploaded()
				}
				return
			}
			if ok && status.Action == "FAILED" {
				log.Printf("WARN: Tor hidden-service descriptor upload failed: %s", status.Reason)
			}
		case <-timer.C:
			log.Printf("WARN: Tor hidden-service descriptor was not confirmed uploaded within 60 seconds")
			return
		}
	}
}

// CircuitID returns the opaque source identifier Tor exports in its HAProxy
// PROXY header. Call it with the accepted connection from BackendListener.
func CircuitID(conn net.Conn) string {
	if conn == nil {
		return ""
	}
	address := conn.RemoteAddr()
	if address == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(address.String())
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil || !strings.HasPrefix(strings.ToLower(ip.String()), "fc") {
		return ""
	}
	return strings.ToLower(strings.TrimPrefix(ip.String(), "fc"))
}

func (s *TorService) OnionAddress() string {
	if s == nil {
		return ""
	}
	return s.onionAddress
}

// OutboundEnabled reports whether this service routes outbound requests through Tor.
func (s *TorService) OutboundEnabled() bool { return s != nil && s.dialer != nil }

// GetHTTPClient implements the service-level HTTP-client interface.
func (s *TorService) GetHTTPClient(useTor bool) *http.Client {
	client := &http.Client{Timeout: 30 * time.Second}
	if !useTor || s == nil || s.dialer == nil {
		return client
	}
	transport := httpclient.CloneDefaultTransport()
	transport.Proxy = nil
	transport.DialContext = s.dialer.DialContext
	client.Transport = httpclient.WrapServerTransport(transport)
	return client
}

func (s *TorService) Close() error {
	if s == nil {
		return nil
	}
	var closeErr error
	s.closeOnce.Do(func() {
		if s.listener != nil {
			_ = s.listener.Close()
		}
		if s.ctrl != nil {
			_ = s.ctrl.Signal("SHUTDOWN")
			_ = s.ctrl.Close()
		}
		if s.cmd == nil || s.cmd.Process == nil {
			return
		}
		select {
		case <-s.done:
			return
		case <-time.After(10 * time.Second):
		}
		if runtimeGOOSUnix() {
			_ = s.cmd.Process.Signal(syscall.SIGTERM)
		} else {
			_ = s.cmd.Process.Kill()
		}
		select {
		case <-s.done:
			return
		case <-time.After(5 * time.Second):
		}
		_ = s.cmd.Process.Kill()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
			closeErr = errors.New("tor process did not exit after kill")
		}
	})
	return closeErr
}

func runtimeGOOSUnix() bool { return os.PathSeparator == '/' }

type cappedBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	originalLength := len(p)
	b.mu.Lock()
	defer b.mu.Unlock()
	const capBytes = 8192
	if len(b.data)+len(p) > capBytes {
		p = p[len(p)-(capBytes-len(b.data)):]
	}
	b.data = append(b.data, p...)
	return originalLength, nil
}
func (b *cappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}
