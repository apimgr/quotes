package overlay

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func TestI2PManagerDisabledDoesNotCreateRuntimeFilesOrPorts(t *testing.T) {
	root := t.TempDir()
	manager := NewI2PManager(context.Background(), config.I2PConfig{Enabled: false}, filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "log"), nil)
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	status := manager.Status()
	if status.Enabled || status.Running || status.State != "disabled" || status.Provider != I2PProviderNone {
		t.Fatalf("disabled status = %#v", status)
	}
	if manager.BackendAddress() != "" || manager.EepsiteAddress() != "" {
		t.Fatal("disabled manager exposed backend or address")
	}
	if _, err := os.Stat(filepath.Join(root, "config")); !os.IsNotExist(err) {
		t.Fatalf("disabled manager touched configuration directory: %v", err)
	}
}

func TestI2PManagerRestartUpdateAndCloseLifecycle(t *testing.T) {
	root := t.TempDir()
	manager := NewI2PManager(context.Background(), config.I2PConfig{Enabled: false}, filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "log"), nil)
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Start(); err != nil {
		t.Fatalf("repeated Start should be idempotent: %v", err)
	}
	if err := manager.Restart(); err != nil {
		t.Fatal(err)
	}
	if status := manager.Status(); status.State != "disabled" || status.Enabled {
		t.Fatalf("disabled manager after restart = %#v", status)
	}
	if err := manager.UpdateConfig(config.I2PConfig{Enabled: true, Binary: filepath.Join(root, "missing-i2pd"), SAMAddress: "127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	deadline := time.After(3 * time.Second)
	for manager.Status().State != "no_provider" {
		select {
		case <-deadline:
			t.Fatalf("manager did not settle after missing-provider update: %#v", manager.Status())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if status := manager.Status(); status.State != "no_provider" || status.Running {
		t.Fatalf("missing provider after update = %#v", status)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if status := manager.Status(); status.State != "disabled" || status.Running {
		t.Fatalf("manager after close = %#v", status)
	}
}

func TestI2PManagerUsesSAMWithBackendReadyBeforeForward(t *testing.T) {
	root := t.TempDir()
	samListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	forwarded := make(chan string, 1)
	go serveFakeSAM(ctx, t, samListener, forwarded)

	cfg := config.I2PConfig{Enabled: true, SAMAddress: samListener.Addr().String(), SignatureType: 7, InboundLength: 3, OutboundLength: 3, InboundQuantity: 5, OutboundQuantity: 5, BootstrapTimeout: 2}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.RemoteAddr != "127.0.0.1:0" {
			t.Errorf("backend remote address = %q", r.RemoteAddr)
		}
		if r.Header.Get("X-I2P-Client") != "" {
			t.Error("I2P-supplied headers were not stripped")
		}
		_, _ = io.WriteString(w, "i2p-backend-ready")
	})
	manager := NewI2PManager(ctx, cfg, filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "log"), handler)
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })

	deadline := time.After(5 * time.Second)
	for manager.Status().State != "running" {
		select {
		case <-deadline:
			t.Fatalf("manager did not become running: %#v", manager.Status())
		case <-time.After(10 * time.Millisecond):
		}
	}
	status := manager.Status()
	if status.Provider != I2PProviderSAM || !status.Enabled || !status.Running || !strings.HasSuffix(status.Hostname, ".b32.i2p") {
		t.Fatalf("running status = %#v", status)
	}
	select {
	case response := <-forwarded:
		if !strings.Contains(response, "i2p-backend-ready") {
			t.Fatalf("forwarded response = %q", response)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SAM forward did not reach the ready backend listener")
	}
	keyPath := filepath.Join(root, "data", "i2p", "site", "site-keys.dat")
	if info, err := os.Stat(keyPath); err != nil {
		t.Fatal(err)
	} else if info.Mode().Perm() != 0600 {
		t.Fatalf("destination key mode = %04o, want 0600", info.Mode().Perm())
	}
	if got := manager.BackendAddress(); !strings.HasPrefix(got, "127.0.0.1:") {
		t.Fatalf("backend address = %q, want loopback", got)
	}
}

func TestI2PManagerNoProviderDoesNotAllocateBackend(t *testing.T) {
	root := t.TempDir()
	cfg := config.I2PConfig{Enabled: true, Binary: filepath.Join(root, "missing-i2pd"), SAMAddress: "127.0.0.1:1", BootstrapTimeout: 1}
	manager := NewI2PManager(context.Background(), cfg, filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "log"), nil)
	if err := manager.Start(); err != nil {
		t.Fatal(err)
	}
	if status := manager.Status(); status.Enabled || (status.State != "disabled" && status.State != "no_provider") || status.Provider != I2PProviderNone {
		t.Fatalf("configured manager before provider discovery = %#v", status)
	}
	deadline := time.After(3 * time.Second)
	for manager.Status().State != "no_provider" {
		select {
		case <-deadline:
			t.Fatalf("manager status = %#v, want no_provider", manager.Status())
		case <-time.After(10 * time.Millisecond):
		}
	}
	if manager.BackendAddress() != "" {
		t.Fatalf("no-provider state allocated a backend: %q", manager.BackendAddress())
	}
	if _, err := os.Stat(filepath.Join(root, "config")); !os.IsNotExist(err) {
		t.Fatalf("no-provider state wrote configuration: %v", err)
	}
}

func TestRenderI2PDConfigDisablesUnneededServices(t *testing.T) {
	configText := renderI2PDConfig(42123, "/var/log/apimgr/quotes/i2pd.log")
	for _, fragment := range []string{
		"notransit = true", "floodfill = false", "address = 127.0.0.1", "port = 42123",
		"[http]\nenabled = false", "[httpproxy]\nenabled = false", "[socksproxy]\nenabled = false",
		"[bob]\nenabled = false", "[i2cp]\nenabled = false", "[i2pcontrol]\nenabled = false", "[upnp]\nenabled = false",
	} {
		if !strings.Contains(configText, fragment) {
			t.Errorf("i2pd configuration lacks %q", fragment)
		}
	}
	for _, port := range []string{"7070", "4444", "4447", "7654"} {
		if strings.Contains(configText, "port = "+port) {
			t.Errorf("i2pd configuration opens prohibited port %s", port)
		}
	}
}

func TestI2PRuntimeFileHelpersAndManagedProcessSafety(t *testing.T) {
	root := t.TempDir()
	configDir, dataDir, logDir := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "logs")
	if err := ensureI2PDirectories(configDir, dataDir, logDir); err != nil {
		t.Fatal(err)
	}
	for _, directory := range []string{filepath.Join(configDir, "i2p"), filepath.Join(dataDir, "i2p"), filepath.Join(dataDir, "i2p", "site")} {
		info, err := os.Stat(directory)
		if err != nil || info.Mode().Perm() != 0700 {
			t.Errorf("I2P directory %q mode/info = %v, %v", directory, info, err)
		}
	}
	configuration := filepath.Join(configDir, "i2p", "i2pd.conf")
	if err := writeI2PDConfiguration(configuration, "sam.enabled = true\n"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(configuration)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("I2P config mode/info = %v, %v", info, err)
	}
	contents, err := os.ReadFile(configuration)
	if err != nil || string(contents) != "sam.enabled = true\n" {
		t.Fatalf("I2P configuration = %q, %v", contents, err)
	}
	if err := reapManagedI2PD(filepath.Join(root, "missing.pid"), "/bin/i2pd"); err != nil {
		t.Fatalf("missing stale PID file: %v", err)
	}
	pidPath := filepath.Join(root, "i2pd.pid")
	if err := os.WriteFile(pidPath, []byte("not-a-pid"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reapManagedI2PD(pidPath, "/bin/i2pd"); err == nil {
		t.Fatal("malformed stale PID file was accepted")
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0600); err != nil {
		t.Fatal(err)
	}
	if err := reapManagedI2PD(pidPath, "/bin/i2pd"); err == nil || !strings.Contains(err.Error(), "refusing to signal") {
		t.Fatalf("unmanaged process was not safely rejected: %v", err)
	}
	if runtime.GOOS == "linux" {
		stalePath := filepath.Join(root, "dead-i2pd.pid")
		if err := os.WriteFile(stalePath, []byte("2147483647\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := reapManagedI2PD(stalePath, "/bin/i2pd"); err != nil {
			t.Fatalf("dead stale PID file was not removed: %v", err)
		}
		if _, err := os.Stat(stalePath); !os.IsNotExist(err) {
			t.Fatalf("dead stale PID file remains: %v", err)
		}
	}
	if !sameExecutable("/usr/bin/i2pd (deleted)", "/usr/bin/i2pd") || sameExecutable("/usr/bin/other", "/usr/bin/i2pd") {
		t.Fatal("managed executable identity comparison returned an unexpected result")
	}
	if err := stopManagedI2PD(nil, nil); err != nil || (&i2pService{}).close() != nil || samControlHealthy(nil) {
		t.Fatalf("nil/empty I2P cleanup helpers returned an error or healthy status: %v", err)
	}
}

func TestI2PStartDedicatedProcessSetupFailureAndWaitCancellation(t *testing.T) {
	root := t.TempDir()
	configDir, dataDir, logDir := filepath.Join(root, "config"), filepath.Join(root, "data"), filepath.Join(root, "logs")
	if err := os.MkdirAll(logDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ensureI2PDirectories(configDir, dataDir, logDir); err != nil {
		t.Fatal(err)
	}
	manager := NewI2PManager(context.Background(), config.I2PConfig{}, configDir, dataDir, logDir, nil)
	service := &i2pService{}
	if _, err := manager.startI2PD(context.Background(), filepath.Join(root, "missing-i2pd"), service); err == nil || !strings.Contains(err.Error(), "start dedicated i2pd process") {
		t.Fatalf("startI2PD() missing binary error = %v", err)
	}
	for _, path := range []string{
		filepath.Join(configDir, "i2p", "i2pd.conf"),
		filepath.Join(configDir, "i2p", "tunnels.conf"),
		filepath.Join(configDir, "i2p", "tunnels.d"),
		filepath.Join(logDir, "i2pd.log"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("dedicated i2pd setup did not create %q: %v", path, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dataDir, "i2p", "i2pd.pid")); !os.IsNotExist(err) {
		t.Fatalf("failed i2pd startup left a PID file: %v", err)
	}
	if !waitI2P(context.Background(), time.Millisecond) {
		t.Fatal("waitI2P did not report an elapsed timer")
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if waitI2P(canceled, time.Hour) {
		t.Fatal("waitI2P reported success after cancellation")
	}
}

func TestSAMAvailabilityProbeCompletesHandshakeAndQuit(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serveFakeSAM(ctx, t, listener, make(chan string, 1))
	probeCtx, probeCancel := context.WithTimeout(ctx, 2*time.Second)
	defer probeCancel()
	if !samIsAvailable(probeCtx, listener.Addr().String()) {
		t.Fatal("valid SAM server was reported unavailable")
	}
}

func serveFakeSAM(ctx context.Context, t *testing.T, listener net.Listener, forwarded chan<- string) {
	t.Helper()
	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()
	var privData [387]byte
	priv := "PRIV=" + encodeI2PBase64(privData[:])
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer func() { _ = conn.Close() }()
			reader := bufio.NewReader(conn)
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
			_, _ = io.WriteString(conn, "HELLO REPLY RESULT=OK VERSION=3.3\n")
			command, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			switch {
			case strings.HasPrefix(command, "QUIT"):
				_, _ = io.WriteString(conn, "QUIT REPLY RESULT=OK\n")
			case strings.HasPrefix(command, "DEST GENERATE"):
				_, _ = fmt.Fprintf(conn, "DEST REPLY RESULT=OK PUB=public %s\n", priv)
			case strings.HasPrefix(command, "SESSION CREATE"):
				if strings.Contains(command, "DESTINATION=PRIV=") || !strings.Contains(command, "DESTINATION="+strings.TrimPrefix(priv, "PRIV=")) {
					t.Errorf("SESSION CREATE did not send the private-key value without its PRIV field name")
				}
				_, _ = io.WriteString(conn, "SESSION STATUS RESULT=OK\n")
			case strings.HasPrefix(command, "STREAM FORWARD"):
				if !strings.Contains(command, "SILENT=true") {
					forwarded <- "missing SILENT=true"
					return
				}
				var port int
				for _, field := range strings.Fields(command) {
					if strings.HasPrefix(field, "PORT=") {
						port, _ = strconv.Atoi(strings.TrimPrefix(field, "PORT="))
					}
				}
				if port == 0 {
					forwarded <- "backend port missing"
					return
				}
				backend, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
				if err != nil {
					forwarded <- "backend listener was not ready: " + err.Error()
					return
				}
				_, _ = io.WriteString(backend, "GET /ready HTTP/1.1\r\nHost: test.b32.i2p\r\nX-I2P-Client: untrusted\r\nConnection: close\r\n\r\n")
				body, _ := io.ReadAll(backend)
				_ = backend.Close()
				forwarded <- string(body)
				_, _ = io.WriteString(conn, "STREAM STATUS RESULT=OK\n")
			default:
				return
			}
		}(conn)
	}
}
