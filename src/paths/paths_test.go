package paths

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDirectoryHelpers(t *testing.T) {
	if !IsRunningInContainer() {
		t.Skip("container detection depends on test runtime")
	}
	dirs := GetDirectories()
	if dirs.Config != "/config/quotes" || dirs.Data != "/data/quotes" || dirs.Logs != "/data/log/quotes" {
		t.Fatalf("container directories = %#v", dirs)
	}
	root := t.TempDir()
	dirs = Directories{Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"), Logs: filepath.Join(root, "logs")}
	if err := EnsureDirectories(dirs); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{dirs.Config, dirs.Data, dirs.Logs} {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			t.Fatalf("directory %q: %v", dir, err)
		}
	}
	extra := filepath.Join(root, "extra")
	if err := EnsureDir(extra); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(extra); err != nil || !info.IsDir() {
		t.Fatalf("extra directory: %v", err)
	}
	if GetBackupDir() != "/data/backups/quotes" {
		t.Fatalf("backup directory = %q", GetBackupDir())
	}
}

func TestDefaultDirs(t *testing.T) {
	cfg, data, logs := GetDefaultDirs("demo")
	if cfg == "" || data == "" || logs == "" {
		t.Fatalf("empty default directories: %q %q %q", cfg, data, logs)
	}
}

func TestSafeDirPathPreservesAbsoluteAndRejectsUnsafeInput(t *testing.T) {
	clean, err := SafeDirPath("/var/lib/apimgr/quotes")
	if err != nil || clean != filepath.Clean("/var/lib/apimgr/quotes") {
		t.Fatalf("absolute path = %q, %v", clean, err)
	}
	if clean, err := SafeDirPath("relative/path"); err != nil || clean != filepath.Clean("relative/path") {
		t.Fatalf("relative path = %q, %v", clean, err)
	}
	for _, input := range []string{"", "../outside", "nested/../outside", "bad\npath", "bad\x00path"} {
		if _, err := SafeDirPath(input); err == nil {
			t.Errorf("SafeDirPath accepted %q", input)
		}
	}
}

func TestSafePathNormalizesIdentifiersAndRejectsTraversal(t *testing.T) {
	for input, want := range map[string]string{
		"/myadmin/":  "myadmin",
		"//admin":    "admin",
		"/my//admin": "my/admin",
		"///a//b///": "a/b",
	} {
		got, err := SafePath(input)
		if err != nil || got != want {
			t.Errorf("SafePath(%q) = %q, %v; want %q", input, got, err, want)
		}
	}
	for _, input := range []string{"/../admin", "/server/admin/../secret", "....", "/Admin", "/server/<script>"} {
		if _, err := SafePath(input); err == nil {
			t.Errorf("SafePath accepted %q", input)
		}
	}
}

func TestSafeResourcePathPreservesNamesAndRejectsUnsafeSegments(t *testing.T) {
	got, err := SafeResourcePath("/static/css/Report_2024..pdf")
	if err != nil || got != "static/css/Report_2024..pdf" {
		t.Fatalf("SafeResourcePath returned %q, %v", got, err)
	}
	for _, input := range []string{"", "../secret", "folder/..", `.hidden`, `folder\\secret`, strings.Repeat("a", 256)} {
		if _, err := SafeResourcePath(input); err == nil {
			t.Errorf("SafeResourcePath accepted %q", input)
		}
	}
}

func TestSafeFilePathStaysInsideBaseDirectory(t *testing.T) {
	base := t.TempDir()
	got, err := SafeFilePath(base, "css/main.css")
	if err != nil || got != filepath.Join(base, "css", "main.css") {
		t.Fatalf("SafeFilePath returned %q, %v", got, err)
	}
	if _, err := SafeFilePath(base, "../outside"); err == nil {
		t.Fatal("SafeFilePath accepted traversal")
	}
}

func TestPIDFileLifecycleAndCorruptFileCleanup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "quotes.pid")
	if err := AcquirePIDFile(""); err == nil {
		t.Fatal("empty PID path was accepted")
	}
	if err := AcquirePIDFile(path); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != strconv.Itoa(os.Getpid())+"\n" {
		t.Fatalf("PID file contents = %q, %v", data, err)
	}
	if live, pid, err := CheckPIDFile(path); err != nil || live || pid != 0 {
		t.Fatalf("non-Quotes test process should be treated as stale: (%t, %d, %v)", live, pid, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("stale PID file was not removed: %v", err)
	}
	if err := os.WriteFile(path, []byte("not-a-pid"), 0600); err != nil {
		t.Fatal(err)
	}
	if live, pid, err := CheckPIDFile(path); err != nil || live || pid != 0 {
		t.Fatalf("corrupt PID file result = (%t, %d, %v)", live, pid, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("corrupt PID file was not removed: %v", err)
	}
	if err := os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RemovePIDFile(path); err != nil {
		t.Fatal(err)
	}
	if err := RemovePIDFile(path); err != nil {
		t.Fatalf("removing absent PID file should be harmless: %v", err)
	}
	if err := os.WriteFile(path, []byte("1\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := RemovePIDFile(path); err == nil {
		t.Fatal("PID file owned by another process was removed")
	}
}

func TestDefaultDirsForOperatingSystems(t *testing.T) {
	values := map[string]string{}
	getenv := func(key string) string { return values[key] }

	config, data, logs := defaultDirsForOS("demo", "linux", true, "/home/user", getenv)
	if config != "/etc/apimgr/demo" || data != "/var/lib/apimgr/demo" || logs != "/var/log/apimgr/demo" {
		t.Fatalf("root Linux directories = %q %q %q", config, data, logs)
	}

	values["ProgramData"] = `D:\ProgramData`
	config, data, logs = defaultDirsForOS("demo", "windows", true, `C:\Users\user`, getenv)
	if config != filepath.Join(`D:\ProgramData`, OrgName, "demo", "config") || data != filepath.Join(`D:\ProgramData`, OrgName, "demo", "data") || logs != filepath.Join(`D:\ProgramData`, OrgName, "demo", "logs") {
		t.Fatalf("root Windows directories = %q %q %q", config, data, logs)
	}
	windowsAdmin := directoriesForOS("demo", "windows", true, `C:\Users\user`, getenv, false)
	if windowsAdmin.Database != filepath.Join(`D:\ProgramData`, OrgName, "demo", "data", "db") {
		t.Fatalf("root Windows database = %q", windowsAdmin.Database)
	}
	values["ProgramData"] = ""
	config, _, _ = defaultDirsForOS("demo", "windows", true, "", getenv)
	if config != filepath.Join(`C:\ProgramData`, OrgName, "demo", "config") {
		t.Fatalf("default ProgramData config = %q", config)
	}

	values["APPDATA"] = `C:\Roaming`
	values["LOCALAPPDATA"] = `C:\Local`
	config, data, logs = defaultDirsForOS("demo", "windows", false, `C:\Users\user`, getenv)
	if config != filepath.Join(`C:\Roaming`, OrgName, "demo") || data != filepath.Join(`C:\Local`, OrgName, "demo") || logs != filepath.Join(`C:\Local`, OrgName, "demo", "logs") {
		t.Fatalf("user Windows directories = %q %q %q", config, data, logs)
	}
	values["APPDATA"], values["LOCALAPPDATA"] = "", ""
	config, data, _ = defaultDirsForOS("demo", "windows", false, `C:\Users\user`, getenv)
	if config != filepath.Join(`C:\Users\user`, "AppData", "Roaming", OrgName, "demo") || data != filepath.Join(`C:\Users\user`, "AppData", "Local", OrgName, "demo") {
		t.Fatalf("default user Windows directories = %q %q", config, data)
	}

	config, data, logs = defaultDirsForOS("demo", "darwin", false, "/Users/user", getenv)
	if config != "/Users/user/Library/Application Support/apimgr/demo" || data != config || logs != "/Users/user/Library/Logs/apimgr/demo" {
		t.Fatalf("user macOS directories = %q %q %q", config, data, logs)
	}

	values["XDG_CONFIG_HOME"], values["XDG_DATA_HOME"] = "/tmp/config", "/tmp/data"
	config, data, logs = defaultDirsForOS("demo", "linux", false, "/home/user", getenv)
	if config != "/tmp/config/apimgr/demo" || data != "/tmp/data/apimgr/demo" || logs != "/home/user/.local/log/apimgr/demo" {
		t.Fatalf("XDG Linux directories = %q %q %q", config, data, logs)
	}
	values["XDG_CONFIG_HOME"], values["XDG_DATA_HOME"] = "", ""
	config, data, logs = defaultDirsForOS("demo", "linux", false, "/home/user", getenv)
	if config != "/home/user/.config/apimgr/demo" || data != "/home/user/.local/share/apimgr/demo" || logs != "/home/user/.local/log/apimgr/demo" {
		t.Fatalf("default Linux directories = %q %q %q", config, data, logs)
	}
}

func TestDirectoryLayoutForRemainingPlatforms(t *testing.T) {
	getenv := func(string) string { return "" }
	for _, test := range []struct {
		name       string
		goos       string
		privileged bool
		wantConfig string
		wantData   string
		wantBackup string
	}{
		{name: "macOS administrator", goos: "darwin", privileged: true, wantConfig: "/Library/Application Support/apimgr/demo", wantData: "/Library/Application Support/apimgr/demo/data", wantBackup: "/Library/Backups/apimgr/demo"},
		{name: "BSD administrator", goos: "freebsd", privileged: true, wantConfig: "/usr/local/etc/apimgr/demo", wantData: "/var/db/apimgr/demo", wantBackup: "/var/backups/apimgr/demo"},
		{name: "macOS user", goos: "darwin", wantConfig: "/Users/demo/Library/Application Support/apimgr/demo", wantData: "/Users/demo/Library/Application Support/apimgr/demo", wantBackup: "/Users/demo/Library/Backups/apimgr/demo"},
		{name: "BSD user fallback", goos: "freebsd", wantConfig: "/Users/demo/.config/apimgr/demo", wantData: "/Users/demo/.local/share/apimgr/demo", wantBackup: "/Users/demo/.local/share/Backups/apimgr/demo"},
	} {
		t.Run(test.name, func(t *testing.T) {
			dirs := directoriesForOS("demo", test.goos, test.privileged, "/Users/demo", getenv, false)
			if dirs.Config != test.wantConfig || dirs.Data != test.wantData || dirs.Backup != test.wantBackup {
				t.Fatalf("directories = %#v", dirs)
			}
			if test.name == "macOS administrator" && dirs.Database != filepath.Join(test.wantData, "db") {
				t.Fatalf("macOS administrator database = %q", dirs.Database)
			}
		})
	}
	container := directoriesForOS("demo", "linux", true, "/root", getenv, true)
	if container.Config != "/config/demo" || container.Data != "/data/demo" || container.Database != "/data/db/sqlite" || container.PID != "/data/demo/demo.pid" {
		t.Fatalf("container directories = %#v", container)
	}
}

func TestConfigureOverridesAndRejectsUnsafePaths(t *testing.T) {
	directoryMu.Lock()
	previous := resolvedDirectories
	directoryMu.Unlock()
	t.Cleanup(func() {
		directoryMu.Lock()
		resolvedDirectories = previous
		directoryMu.Unlock()
	})
	if _, err := Configure(Overrides{Data: "../unsafe"}); err == nil {
		t.Fatal("unsafe data override was accepted")
	}
	if _, err := Configure(Overrides{PID: "/"}); err == nil {
		t.Fatal("directory path was accepted as a PID file")
	}
	root := t.TempDir()
	dirs, err := Configure(Overrides{
		Config: filepath.Join(root, "config"), Data: filepath.Join(root, "data"),
		Cache: filepath.Join(root, "cache"), Logs: filepath.Join(root, "logs"),
		Backup: filepath.Join(root, "backup"), PID: filepath.Join(root, "run", "quotes.pid"),
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{dirs.Config, dirs.Data, dirs.Cache, dirs.Logs, dirs.Backup, dirs.PID} {
		if !filepath.IsAbs(path) {
			t.Errorf("configured path is not absolute: %q", path)
		}
	}
	if dirs.Database != filepath.Join(dirs.Data, "db") || dirs.Security != filepath.Join(dirs.Data, "security") || dirs.SSL != filepath.Join(dirs.Config, "ssl") {
		t.Fatalf("derived directories = %#v", dirs)
	}
}

func TestConfigureDirectoryEnvironmentPrecedence(t *testing.T) {
	directoryMu.Lock()
	previous := resolvedDirectories
	directoryMu.Unlock()
	t.Cleanup(func() {
		directoryMu.Lock()
		resolvedDirectories = previous
		directoryMu.Unlock()
	})
	root := t.TempDir()
	for name, value := range map[string]string{
		"CONFIG_DIR":   filepath.Join(root, "env-config"),
		"DATA_DIR":     filepath.Join(root, "env-data"),
		"LOG_DIR":      filepath.Join(root, "env-logs"),
		"DATABASE_DIR": filepath.Join(root, "env-database"),
		"BACKUP_DIR":   filepath.Join(root, "env-backups"),
	} {
		t.Setenv(name, value)
	}
	flagConfig := filepath.Join(root, "flag-config")
	flagData := filepath.Join(root, "flag-data")
	flagBackup := filepath.Join(root, "flag-backups")
	dirs, err := Configure(Overrides{Config: flagConfig, Data: flagData, Backup: flagBackup})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"config": flagConfig, "data": flagData, "logs": filepath.Join(root, "env-logs"),
		"database": filepath.Join(root, "env-database"), "backup": flagBackup,
		"ssl": filepath.Join(flagConfig, "ssl"), "security": filepath.Join(flagData, "security"),
	}
	got := map[string]string{
		"config": dirs.Config, "data": dirs.Data, "logs": dirs.Logs,
		"database": dirs.Database, "backup": dirs.Backup,
		"ssl": dirs.SSL, "security": dirs.Security,
	}
	for name, path := range got {
		absolute, absErr := filepath.Abs(want[name])
		if absErr != nil {
			t.Fatal(absErr)
		}
		if path != absolute {
			t.Errorf("%s directory = %q, want %q", name, path, absolute)
		}
	}
}

func TestConfigureRejectsUnsafeDirectoryEnvironment(t *testing.T) {
	directoryMu.Lock()
	previous := resolvedDirectories
	directoryMu.Unlock()
	t.Cleanup(func() {
		directoryMu.Lock()
		resolvedDirectories = previous
		directoryMu.Unlock()
	})
	t.Setenv("CONFIG_DIR", "../unsafe")
	if _, err := Configure(Overrides{}); err == nil {
		t.Fatal("unsafe CONFIG_DIR was accepted")
	}
}

func TestContainerDetectionOverridesAndPortSelection(t *testing.T) {
	t.Setenv("INVOCATION_ID", "systemd-unit")
	t.Setenv("RC_SVCNAME", "quotes")
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	t.Setenv("container", "podman")
	if IsRunningInContainer() {
		t.Fatal("service-manager environment was misclassified as a container")
	}
	t.Setenv("INVOCATION_ID", "")
	t.Setenv("RC_SVCNAME", "")
	if !IsRunningInContainer() {
		t.Fatal("container environment was not recognized")
	}
	if got := DefaultPort(); got != "80" {
		t.Fatalf("container default port = %q, want 80", got)
	}
}
