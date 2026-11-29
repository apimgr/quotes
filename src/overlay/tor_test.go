package overlay

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/apimgr/quotes/src/config"
)

func TestRenderTorrcHardensServiceAndSeparatesBackend(t *testing.T) {
	cfg := config.TorConfig{UseNetwork: true, SafeLogging: true, MaxCircuits: 24, CircuitTimeout: 45, MaxStreamsPerCircuit: 90, CloseCircuitOnStreamLimit: true, BandwidthRate: "1 MB", BandwidthBurst: "2 MB", MaxMonthlyBandwidth: "100 GB", NumIntroPoints: 5, VirtualPort: 8080}
	torrc := renderTorrc(cfg, "/private/data/tor", "/private/data/tor/site", 64231, 2345)
	for _, expected := range []string{
		"DataDirectory \"/private/data/tor\"\n", "ControlPort 127.0.0.1:auto\n", "CookieAuthentication 1\n",
		"DisableNetwork 1\n", "__OwningControllerProcess 2345\n", "SocksPort 127.0.0.1:auto\n",
		"SafeLogging 1\n", "ExitRelay 0\n", "ExitPolicy reject *:*\n", "ORPort 0\n", "DirPort 0\n",
		"VanguardsLiteEnabled 1\n", "HiddenServiceDir \"/private/data/tor/site\"\n", "HiddenServiceVersion 3\n",
		"HiddenServicePort 8080 127.0.0.1:64231\n", "HiddenServiceExportCircuitID haproxy\n",
	} {
		if !strings.Contains(torrc, expected) {
			t.Errorf("torrc missing %q", expected)
		}
	}
	if strings.Contains(torrc, "HiddenServicePort 8080 127.0.0.1:80\n") {
		t.Fatal("virtual port was incorrectly used as the local backend")
	}
}

func TestRenderTorrcDisablesUnusedSocksAndAccounting(t *testing.T) {
	torrc := renderTorrc(config.TorConfig{MaxMonthlyBandwidth: "unlimited"}, "/data/tor", "/data/tor/site", 60001, 17)
	if !strings.Contains(torrc, "SocksPort 0\n") {
		t.Fatal("SocksPort must be disabled when outbound Tor is off")
	}
	if strings.Contains(torrc, "AccountingMax") {
		t.Fatal("unlimited monthly bandwidth must omit AccountingMax")
	}
}

func TestTorManagerMissingBinaryAndClosedState(t *testing.T) {
	manager := NewTorManager(context.Background(), config.TorConfig{Binary: filepath.Join(t.TempDir(), "missing-tor")})
	if manager.Status().State != "disabled" || manager.BackendListener() != nil || manager.OnionAddress() != "" {
		t.Fatalf("initial Tor manager state = %#v", manager.Status())
	}
	for _, useTor := range []bool{false, true} {
		if client := manager.GetHTTPClient(useTor); client.Timeout != 30*time.Second || client.Transport != nil {
			t.Fatalf("unconfigured Tor client for useTor=%t = %#v", useTor, client)
		}
	}
	if err := manager.startAndWait(); err == nil {
		t.Fatal("startAndWait accepted a missing Tor binary")
	}
	if err := manager.Start(); err != nil {
		t.Fatalf("missing Tor binary should not make startup fatal: %v", err)
	}
	if status := manager.Status(); status.State != "disabled" || status.Enabled || status.Running {
		t.Fatalf("missing binary status = %#v", status)
	}
	if err := manager.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("Close should be idempotent: %v", err)
	}
	if err := manager.Start(); err == nil {
		t.Fatal("closed Tor manager accepted Start")
	}
	if err := manager.UpdateConfig(config.TorConfig{}); err == nil {
		t.Fatal("closed Tor manager accepted UpdateConfig")
	}
	if _, err := manager.RegenerateAddress(); err == nil {
		t.Fatal("closed Tor manager accepted address regeneration")
	}
	if err := manager.Restart(); err == nil {
		t.Fatal("closed Tor manager accepted Restart")
	}
	if _, err := manager.ApplyKeys(nil); err == nil {
		t.Fatal("Tor manager accepted an empty private key")
	}
	if _, err := manager.ApplyKeys([]byte("private key")); err == nil {
		t.Fatal("closed Tor manager accepted key installation")
	}
}

func TestTorManagerCloseIgnoresListenerClosedByHTTPServer(t *testing.T) {
	manager := NewTorManager(context.Background(), config.TorConfig{})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	manager.listener = listener
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
	if err := manager.Close(); err != nil {
		t.Fatalf("Close after the HTTP server closed its listener: %v", err)
	}
}

func TestBoundedTorTimeouts(t *testing.T) {
	for _, test := range []struct {
		input, fallback, minimum, maximum int
		want                              time.Duration
	}{
		{input: 0, fallback: 30, minimum: 5, maximum: 60, want: 30 * time.Second},
		{input: 2, fallback: 30, minimum: 5, maximum: 60, want: 30 * time.Second},
		{input: 90, fallback: 30, minimum: 5, maximum: 60, want: 30 * time.Second},
		{input: 15, fallback: 30, minimum: 5, maximum: 60, want: 15 * time.Second},
	} {
		if got := boundedSeconds(test.input, test.fallback, test.minimum, test.maximum); got != test.want {
			t.Errorf("boundedSeconds(%d) = %s, want %s", test.input, got, test.want)
		}
	}
}

func TestRenderTorrcBoundsAndEscapesConfigValues(t *testing.T) {
	torrc := renderTorrc(config.TorConfig{
		UseNetwork: true, MaxCircuits: 1000, CircuitTimeout: 1, MaxStreamsPerCircuit: 1,
		NumIntroPoints: 99, VirtualPort: 70000, BandwidthRate: "rate\nExitRelay 1", BandwidthBurst: "burst", MaxMonthlyBandwidth: "unlimited",
	}, `/private/data"/tor`, "/private/site", 61234, 12)
	for _, expected := range []string{
		`DataDirectory "/private/data\"/tor"`, "MaxClientCircuitsPending 32", "CircuitBuildTimeout 60",
		"HiddenServiceNumIntroductionPoints 3", "HiddenServiceMaxStreams 100", "HiddenServicePort 80 127.0.0.1:61234",
		"BandwidthRate rateExitRelay 1",
	} {
		if !strings.Contains(torrc, expected) {
			t.Errorf("bounded Tor config missing %q", expected)
		}
	}
	if strings.Contains(torrc, "AccountingMax") {
		t.Fatal("unlimited bandwidth unexpectedly enabled monthly accounting")
	}
}

func TestWaitTorControlPortRequiresCompleteLoopbackLine(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "control_port")
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(2 * time.Second)
		_ = os.WriteFile(path, []byte("PORT=127.0.0.1:"), 0600)
		time.Sleep(3 * time.Second)
		_ = os.WriteFile(path, []byte("PORT=127.0.0.1:9157\n"), 0600)
	}()
	address, err := waitTorControlPort(ctx, done, path, 7*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if address != "127.0.0.1:9157" {
		t.Fatalf("got control address %q", address)
	}
}

func TestWaitTorControlPortFailsWhenChildExits(t *testing.T) {
	done := make(chan struct{})
	close(done)
	_, err := waitTorControlPort(context.Background(), done, filepath.Join(t.TempDir(), "missing"), time.Second)
	if err == nil || !strings.Contains(err.Error(), "exited") {
		t.Fatalf("expected child-exit error, got %v", err)
	}
}

func TestPrivateFileUsesOwnerOnlyPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "torrc")
	if err := writePrivateFile(path, []byte("ControlPort 127.0.0.1:auto\n")); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0600 {
		t.Fatalf("mode = %o, want 600", info.Mode().Perm())
	}
}

func TestCircuitIDExtractsOpaqueTorIPv6Address(t *testing.T) {
	conn := fakeTorConn{remote: &net.TCPAddr{IP: net.ParseIP("fc00::1234"), Port: 80}}
	if got := CircuitID(conn); got == "" {
		t.Fatal("expected an opaque circuit ID from Tor's PROXY source address")
	}
	for name, value := range map[string]net.Conn{
		"nil connection":     nil,
		"nil remote address": fakeTorConn{},
		"non Tor address":    fakeTorConn{remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 80}},
	} {
		t.Run(name, func(t *testing.T) {
			if got := CircuitID(value); got != "" {
				t.Fatalf("CircuitID() = %q, want empty", got)
			}
		})
	}
}

func TestTorServiceHelpersAndCappedBuffer(t *testing.T) {
	var nilService *TorService
	if nilService.OnionAddress() != "" || nilService.OutboundEnabled() || nilService.GetHTTPClient(true).Timeout != 30*time.Second || nilService.Close() != nil {
		t.Fatal("nil Tor service helpers returned unexpected values")
	}
	service := &TorService{onionAddress: "example.onion"}
	if service.OnionAddress() != "example.onion" || service.OutboundEnabled() {
		t.Fatal("Tor service status helpers returned unexpected values")
	}
	if client := service.GetHTTPClient(false); client.Timeout != 30*time.Second {
		t.Fatalf("HTTP client timeout = %s", client.Timeout)
	}
	if err := service.Close(); err != nil {
		t.Fatalf("empty Tor service close: %v", err)
	}

	var output cappedBuffer
	if n, err := output.Write([]byte("  first  ")); err != nil || n != len("  first  ") || output.String() != "first" {
		t.Fatalf("buffer write = (%d, %v), string = %q", n, err, output.String())
	}
	if n, err := output.Write([]byte(strings.Repeat("x", 9000))); err != nil || n != 9000 {
		t.Fatalf("large buffer write = (%d, %v)", n, err)
	}
	if got := output.String(); len(got) != 8190 || !strings.HasPrefix(got, "first  ") || strings.Trim(got[len("first  "):], "x") != "" {
		t.Fatalf("capped output has unexpected length/content: %d/%q", len(got), got[:min(len(got), 32)])
	}
}

type fakeTorConn struct{ remote net.Addr }

func (fakeTorConn) Read([]byte) (int, error)         { return 0, nil }
func (fakeTorConn) Write([]byte) (int, error)        { return 0, nil }
func (fakeTorConn) Close() error                     { return nil }
func (fakeTorConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (c fakeTorConn) RemoteAddr() net.Addr           { return c.remote }
func (fakeTorConn) SetDeadline(time.Time) error      { return nil }
func (fakeTorConn) SetReadDeadline(time.Time) error  { return nil }
func (fakeTorConn) SetWriteDeadline(time.Time) error { return nil }
