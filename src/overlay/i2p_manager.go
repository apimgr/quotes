package overlay

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/apimgr/quotes/src/config"
)

// I2PProvider identifies the router that owns the SAM tunnel.
type I2PProvider string

const (
	I2PProviderNone I2PProvider = "none"
	I2PProviderI2PD I2PProvider = "i2pd"
	I2PProviderSAM  I2PProvider = "sam"
)

// I2PStatus describes the current eepsite state without exposing private keys.
type I2PStatus struct {
	Enabled  bool
	Running  bool
	State    string
	Provider I2PProvider
	Hostname string
	Backend  string
}

// I2PManager owns the eepsite provider and its dedicated loopback HTTP listener.
type I2PManager struct {
	mu        sync.RWMutex
	root      context.Context
	cancel    context.CancelFunc
	config    config.I2PConfig
	configDir string
	dataDir   string
	logDir    string
	handler   http.Handler
	service   *i2pService
	status    I2PStatus
	started   bool
	runDone   chan struct{}
}

type i2pService struct {
	provider I2PProvider
	sam      *SAMSite
	process  *exec.Cmd
	exited   chan struct{}
	listener net.Listener
	http     *http.Server
	port     int
	pidPath  string
	address  string
}

// NewI2PManager constructs an I2P manager. Directories are explicit so path
// selection remains locked before the application drops privileges.
func NewI2PManager(ctx context.Context, cfg config.I2PConfig, configDir, dataDir, logDir string, handler http.Handler) *I2PManager {
	if ctx == nil {
		ctx = context.Background()
	}
	if handler == nil {
		handler = http.NotFoundHandler()
	}
	return &I2PManager{root: ctx, config: cfg, configDir: configDir, dataDir: dataDir, logDir: logDir, handler: handler, status: I2PStatus{State: "disabled", Provider: I2PProviderNone}}
}

// Start begins provider discovery and bootstrap asynchronously. Missing providers
// are a normal no_provider state; bootstrap failures are recorded as error.
func (m *I2PManager) Start() error {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return nil
	}
	m.started = true
	if !m.config.Enabled {
		m.status = I2PStatus{State: "disabled", Provider: I2PProviderNone}
		m.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(m.root)
	m.cancel = cancel
	done := make(chan struct{})
	m.runDone = done
	m.status = I2PStatus{State: "disabled", Provider: I2PProviderNone}
	m.mu.Unlock()
	go m.run(ctx, done)
	return nil
}

// Restart stops the active provider and starts the current configuration again.
func (m *I2PManager) Restart() error {
	if err := m.Close(); err != nil {
		return err
	}
	m.mu.Lock()
	m.started = false
	m.mu.Unlock()
	return m.Start()
}

// UpdateConfig stops the old eepsite and applies the supplied configuration.
func (m *I2PManager) UpdateConfig(cfg config.I2PConfig) error {
	if err := m.Close(); err != nil {
		return err
	}
	m.mu.Lock()
	m.config = cfg
	m.started = false
	m.mu.Unlock()
	return m.Start()
}

// Status returns a copy of the current status.
func (m *I2PManager) Status() I2PStatus {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.status
}

// EepsiteAddress returns the current b32 address, or an empty string while down.
func (m *I2PManager) EepsiteAddress() string { return m.Status().Hostname }

// BackendAddress returns the loopback target address while the backend is active.
func (m *I2PManager) BackendAddress() string { return m.Status().Backend }

// Close stops the SAM session, backend listener, and app-owned i2pd process.
func (m *I2PManager) Close() error {
	m.mu.Lock()
	cancel, done := m.cancel, m.runDone
	m.cancel, m.service = nil, nil
	m.started = false
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	m.mu.Lock()
	m.runDone = nil
	m.status = I2PStatus{State: "disabled", Provider: I2PProviderNone}
	m.mu.Unlock()
	return nil
}

func (m *I2PManager) run(ctx context.Context, done chan struct{}) {
	defer close(done)
	delay := 5 * time.Second
	for {
		svc, state, err := m.start(ctx)
		if err != nil {
			if errors.Is(err, errNoI2PProvider) {
				m.setStatus(I2PStatus{State: "no_provider", Provider: I2PProviderNone})
				log.Printf("WARN I2P provider unavailable; eepsite remains off")
				return
			}
			m.setStatus(I2PStatus{Enabled: true, State: "error", Provider: state})
			log.Printf("WARN I2P eepsite startup failed: %v", err)
			if strings.Contains(err.Error(), "DUPLICATED_DEST") {
				delay = 60 * time.Second
			}
			if !waitI2P(ctx, delay) {
				return
			}
			delay = min(delay*2, 300*time.Second)
			continue
		}
		m.mu.Lock()
		m.service = svc
		m.status = I2PStatus{Enabled: true, Running: true, State: "running", Provider: svc.provider, Hostname: svc.address, Backend: svc.listener.Addr().String()}
		m.mu.Unlock()
		if !m.monitor(ctx, svc) {
			_ = svc.close()
			m.mu.Lock()
			if m.service == svc {
				m.service = nil
			}
			if ctx.Err() != nil {
				m.status = I2PStatus{State: "disabled", Provider: I2PProviderNone}
			}
			m.mu.Unlock()
			return
		}
		_ = svc.close()
		m.mu.Lock()
		if m.service == svc {
			m.service = nil
		}
		m.mu.Unlock()
		m.setStatus(I2PStatus{Enabled: true, State: "error", Provider: svc.provider})
		if !waitI2P(ctx, delay) {
			return
		}
		delay = min(delay*2, 300*time.Second)
	}
}

func (m *I2PManager) start(ctx context.Context) (*i2pService, I2PProvider, error) {
	cfg := m.config
	if !cfg.Enabled {
		return nil, I2PProviderNone, errI2PDisabled
	}
	samAddress := strings.TrimSpace(cfg.SAMAddress)
	if samAddress == "" {
		samAddress = "127.0.0.1:7656"
	}
	binary := resolveI2PDBinary(cfg.Binary)
	var provider I2PProvider
	if binary != "" {
		provider = I2PProviderI2PD
	} else if samIsAvailable(ctx, samAddress) {
		provider = I2PProviderSAM
	} else {
		return nil, I2PProviderNone, errNoI2PProvider
	}
	m.setStatus(I2PStatus{Enabled: true, State: "starting", Provider: provider})
	if err := ensureI2PDirectories(m.configDir, m.dataDir, m.logDir); err != nil {
		return nil, provider, err
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, provider, fmt.Errorf("allocate I2P backend listener: %w", err)
	}
	service := &i2pService{provider: provider, listener: listener, port: listener.Addr().(*net.TCPAddr).Port}
	service.http = &http.Server{Handler: stripI2PHeaders(m.handler), ReadHeaderTimeout: 5 * time.Second, IdleTimeout: 60 * time.Second}
	go func() {
		if serveErr := service.http.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			log.Printf("WARN I2P backend listener stopped: %v", serveErr)
		}
	}()
	if provider == I2PProviderI2PD {
		samAddress, err = m.startI2PD(ctx, binary, service)
		if err != nil {
			_ = service.close()
			return nil, provider, err
		}
	}
	m.setStatus(I2PStatus{Enabled: true, State: "building", Provider: provider, Backend: listener.Addr().String()})
	keyPath := filepath.Join(m.dataDir, "i2p", "site", "site-keys.dat")
	timeout := time.Duration(cfg.BootstrapTimeout) * time.Second
	if timeout <= 0 {
		timeout = 300 * time.Second
	}
	samSite, err := StartSAMSite(ctx, samAddress, keyPath, service.port, cfg.SignatureType, cfg.InboundLength, cfg.OutboundLength, cfg.InboundQuantity, cfg.OutboundQuantity, timeout)
	if err != nil {
		_ = service.close()
		return nil, provider, err
	}
	service.sam, service.address = samSite, samSite.Address
	return service, provider, nil
}

func (m *I2PManager) startI2PD(ctx context.Context, binary string, svc *i2pService) (string, error) {
	configDir := filepath.Join(m.configDir, "i2p")
	dataDir := filepath.Join(m.dataDir, "i2p")
	confPath := filepath.Join(configDir, "i2pd.conf")
	tunConf := filepath.Join(configDir, "tunnels.conf")
	tunDir := filepath.Join(configDir, "tunnels.d")
	pidPath := filepath.Join(dataDir, "i2pd.pid")
	if err := reapManagedI2PD(pidPath, binary); err != nil {
		return "", err
	}
	svc.pidPath = pidPath
	samListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("allocate private i2pd SAM port: %w", err)
	}
	samPort := samListener.Addr().(*net.TCPAddr).Port
	_ = samListener.Close()
	logPath := filepath.Join(m.logDir, "i2pd.log")
	if err := writeI2PDConfiguration(confPath, renderI2PDConfig(samPort, logPath)); err != nil {
		return "", err
	}
	if err := writeI2PDConfiguration(tunConf, ""); err != nil {
		return "", err
	}
	if err := os.MkdirAll(tunDir, 0700); err != nil {
		return "", fmt.Errorf("create i2pd tunnel directory: %w", err)
	}
	if err := os.Chmod(tunDir, 0700); err != nil {
		return "", fmt.Errorf("secure i2pd tunnel directory: %w", err)
	}
	logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return "", fmt.Errorf("open i2pd log: %w", err)
	}
	if err := logFile.Chmod(0600); err != nil {
		_ = logFile.Close()
		return "", fmt.Errorf("secure i2pd log: %w", err)
	}
	cmd := exec.Command(binary, "--conf", confPath, "--tunconf", tunConf, "--tunnelsdir", tunDir, "--datadir", dataDir, "--pidfile", pidPath)
	setI2PParentDeathSignal(cmd)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err := cmd.Start(); err != nil {
		_ = logFile.Close()
		return "", fmt.Errorf("start dedicated i2pd process: %w", err)
	}
	_ = logFile.Close()
	svc.process = cmd
	svc.exited = make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(svc.exited)
	}()
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)+"\n"), 0600); err != nil {
		_ = stopManagedI2PD(cmd, svc.exited)
		return "", fmt.Errorf("write i2pd pid file: %w", err)
	}
	if err := os.Chmod(pidPath, 0600); err != nil {
		_ = stopManagedI2PD(cmd, svc.exited)
		return "", fmt.Errorf("secure i2pd pid file: %w", err)
	}
	samAddress := fmt.Sprintf("127.0.0.1:%d", samPort)
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		conn, _, probeErr := samConnect(probeCtx, samAddress, 10*time.Second)
		cancel()
		if probeErr == nil {
			_ = conn.Close()
			return samAddress, nil
		}
		select {
		case <-svc.exited:
			return "", fmt.Errorf("i2pd exited before its SAM port opened")
		case <-ctx.Done():
			_ = stopManagedI2PD(cmd, svc.exited)
			return "", ctx.Err()
		case <-deadline.C:
			_ = stopManagedI2PD(cmd, svc.exited)
			return "", fmt.Errorf("i2pd SAM port did not become ready within 60 seconds; see %s", logPath)
		case <-ticker.C:
		}
	}
}

func (m *I2PManager) monitor(ctx context.Context, svc *i2pService) bool {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	failures := 0
	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
			if svc.process != nil {
				select {
				case <-svc.exited:
					return true
				default:
				}
			}
			if svc.provider == I2PProviderSAM {
				samAddress := strings.TrimSpace(m.config.SAMAddress)
				if samAddress == "" {
					samAddress = "127.0.0.1:7656"
				}
				if samIsAvailable(ctx, samAddress) && samControlHealthy(svc.sam) {
					failures = 0
				} else {
					failures++
					if failures >= 3 {
						return true
					}
				}
			}
		}
	}
}

func waitI2P(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// samControlHealthy checks for peer closure without sending commands on the
// socket that owns the SAM session. A timeout means the socket is still open.
func samControlHealthy(site *SAMSite) bool {
	if site == nil || site.control == nil {
		return false
	}
	_ = site.control.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	var b [1]byte
	_, err := site.control.Read(b[:])
	_ = site.control.SetReadDeadline(time.Time{})
	if err == nil {
		return true
	}
	if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		return true
	}
	return false
}

func (m *I2PManager) setStatus(status I2PStatus) {
	m.mu.Lock()
	m.status = status
	m.mu.Unlock()
}

func (s *i2pService) close() error {
	if s == nil {
		return nil
	}
	if s.sam != nil {
		_ = s.sam.Close()
		s.sam = nil
	}
	var closeErr error
	if s.http != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		closeErr = s.http.Shutdown(ctx)
		cancel()
	} else if s.listener != nil {
		closeErr = s.listener.Close()
	}
	if s.process != nil {
		if err := stopManagedI2PD(s.process, s.exited); closeErr == nil {
			closeErr = err
		}
		if closeErr == nil && s.pidPath != "" {
			if err := os.Remove(s.pidPath); err != nil && !errors.Is(err, os.ErrNotExist) {
				closeErr = fmt.Errorf("remove i2pd pid file: %w", err)
			}
		}
		s.process = nil
	}
	return closeErr
}

func resolveI2PDBinary(configured string) string {
	if configured != "" {
		if path, err := exec.LookPath(configured); err == nil {
			return path
		}
	}
	for _, path := range []string{"/usr/bin/i2pd", "/usr/sbin/i2pd", "/usr/local/bin/i2pd", "/opt/homebrew/bin/i2pd"} {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	if path, err := exec.LookPath("i2pd"); err == nil {
		return path
	}
	return ""
}

func samIsAvailable(ctx context.Context, address string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	conn, reader, err := samConnect(probeCtx, address, 5*time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintln(conn, "QUIT"); err != nil {
		return false
	}
	reply, err := reader.ReadString('\n')
	return err == nil && strings.Contains(reply, "RESULT=OK")
}

func ensureI2PDirectories(configDir, dataDir, logDir string) error {
	for _, path := range []string{filepath.Join(configDir, "i2p"), filepath.Join(dataDir, "i2p"), filepath.Join(dataDir, "i2p", "site")} {
		if err := os.MkdirAll(path, 0700); err != nil {
			return fmt.Errorf("create I2P directory %s: %w", path, err)
		}
		if err := os.Chmod(path, 0700); err != nil {
			return fmt.Errorf("secure I2P directory %s: %w", path, err)
		}
	}
	if logDir != "" {
		if err := os.MkdirAll(logDir, 0750); err != nil {
			return fmt.Errorf("create I2P log directory: %w", err)
		}
	}
	return nil
}

func renderI2PDConfig(samPort int, logPath string) string {
	return fmt.Sprintf("daemon = false\nipv4 = true\nipv6 = false\nnotransit = true\nfloodfill = false\nlog = file\nlogfile = %s\nloglevel = warn\n\n[http]\nenabled = false\n[httpproxy]\nenabled = false\n[socksproxy]\nenabled = false\n[sam]\nenabled = true\naddress = 127.0.0.1\nport = %d\n[bob]\nenabled = false\n[i2cp]\nenabled = false\n[i2pcontrol]\nenabled = false\n[upnp]\nenabled = false\n", logPath, samPort)
}

func writeI2PDConfiguration(path, content string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".i2pd-*.tmp")
	if err != nil {
		return fmt.Errorf("create i2pd configuration: %w", err)
	}
	tempPath := tmp.Name()
	defer func() { _ = os.Remove(tempPath) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(content); err != nil {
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
	if err := os.Rename(tempPath, path); err != nil {
		return fmt.Errorf("persist i2pd configuration: %w", err)
	}
	return nil
}

func reapManagedI2PD(pidPath, binary string) error {
	data, err := os.ReadFile(pidPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read stale i2pd pid file: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return fmt.Errorf("invalid managed i2pd pid file %s", pidPath)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return os.Remove(pidPath)
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); errors.Is(err, os.ErrNotExist) {
			return os.Remove(pidPath)
		}
	}
	if !isManagedI2PD(pid, binary) {
		return fmt.Errorf("refusing to signal process %d because it is not the managed i2pd executable", pid)
	}
	if err := process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("stop stale i2pd process %d: %w", pid, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if process.Signal(syscall.Signal(0)) != nil {
			return os.Remove(pidPath)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return fmt.Errorf("kill stale i2pd process %d: %w", pid, err)
	}
	return os.Remove(pidPath)
}

func isManagedI2PD(pid int, binary string) bool {
	if runtime.GOOS == "linux" {
		exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		return err == nil && sameExecutable(exe, binary)
	}
	if runtime.GOOS == "windows" {
		output, err := exec.Command("tasklist", "/FI", fmt.Sprintf("PID eq %d", pid), "/FO", "CSV", "/NH").Output()
		if err != nil {
			return false
		}
		image := strings.Trim(strings.SplitN(string(output), ",", 2)[0], "\" \r\n")
		return strings.EqualFold(filepath.Base(image), filepath.Base(binary))
	}
	output, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return false
	}
	return filepath.Base(strings.TrimSpace(string(output))) == filepath.Base(binary)
}

func sameExecutable(processPath, configured string) bool {
	processPath = strings.TrimSuffix(processPath, " (deleted)")
	processAbs, err1 := filepath.Abs(processPath)
	configuredAbs, err2 := filepath.Abs(configured)
	return err1 == nil && err2 == nil && filepath.Clean(processAbs) == filepath.Clean(configuredAbs)
}

func stopManagedI2PD(cmd *exec.Cmd, exited <-chan struct{}) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	if runtime.GOOS == "windows" {
		_ = cmd.Process.Kill()
	} else {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	select {
	case <-exited:
		return nil
	case <-time.After(10 * time.Second):
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		select {
		case <-exited:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("i2pd process did not exit after kill")
		}
	}
}

func stripI2PHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		clone := r.Clone(r.Context())
		clone.Header = r.Header.Clone()
		for name := range clone.Header {
			if strings.HasPrefix(strings.ToLower(name), "x-i2p-") {
				clone.Header.Del(name)
			}
		}
		clone.RemoteAddr = "127.0.0.1:0"
		next.ServeHTTP(w, clone)
	})
}

var (
	errI2PDisabled   = errors.New("I2P disabled")
	errNoI2PProvider = errors.New("no I2P provider available")
)
