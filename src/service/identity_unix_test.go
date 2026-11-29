//go:build linux || darwin || freebsd || openbsd || netbsd

package service

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureServiceParentIsTraversable(t *testing.T) {
	parent := filepath.Join(t.TempDir(), "org")
	if err := os.Mkdir(parent, 0700); err != nil {
		t.Fatal(err)
	}
	if err := ensureServiceParent(parent); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(parent)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0755 {
		t.Fatalf("parent mode = %04o, want 0755", got)
	}
}

func TestEnsureServiceParentRejectsSymlink(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "org")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := ensureServiceParent(link); err == nil {
		t.Fatal("expected symlink parent to be rejected")
	}
}

func TestUnprivilegedServiceFiles(t *testing.T) {
	if _, err := os.Stat("/.dockerenv"); err != nil {
		t.Skip("service file integration test is isolated to the Docker test environment")
	}
	oldEffectiveUID, oldManagerDetection := effectiveUID, serviceManagerDetection
	effectiveUID = func() int { return 1000 }
	serviceManagerDetection = func() ServiceType { return ServiceSystemd }
	t.Cleanup(func() { effectiveUID, serviceManagerDetection = oldEffectiveUID, oldManagerDetection })
	home := t.TempDir()
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(home, "commands.log")
	stub := "#!/bin/sh\ncase \"$0\" in */systemctl) tool=systemctl ;; *) tool=launchctl ;; esac\nprintf '%s: %s\\n' \"$tool\" \"$*\" >> \"$SYSTEMCTL_LOG\"\ncase \"$*\" in *is-active*) printf 'active\\n' ;; *is-enabled*) printf 'enabled\\n' ;; *show*) printf '1234\\n' ;; esac\n"
	for _, name := range []string{"systemctl", "launchctl"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(stub), 0755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", bin)
	t.Setenv("SYSTEMCTL_LOG", logPath)
	if err := Install(); err != nil {
		t.Fatal(err)
	}
	servicePath := filepath.Join(home, ".config", "systemd", "user", appName+".service")
	serviceFile, err := os.ReadFile(servicePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(serviceFile), "Description=Quotes API Server") || !strings.Contains(string(serviceFile), GetBinaryPath()) {
		t.Fatalf("user systemd unit missing service metadata: %s", serviceFile)
	}
	if err := Start(); err != nil {
		t.Fatal(err)
	}
	installed, state, autoStart, pid := Status()
	if installed != "installed" || state != "running" || autoStart != "enabled" || pid != "1234" {
		t.Fatalf("Status() = (%q, %q, %q, %q)", installed, state, autoStart, pid)
	}
	if err := Stop(); err != nil {
		t.Fatal(err)
	}
	if err := Restart(); err != nil {
		t.Fatal(err)
	}
	if err := Reload(); err != nil {
		t.Fatal(err)
	}
	if err := Disable(); err != nil {
		t.Fatal(err)
	}
	if err := Uninstall(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(servicePath); !os.IsNotExist(err) {
		t.Fatalf("uninstall left the user service file behind: %v", err)
	}
	if err := installLaunchd(); err != nil {
		t.Fatal(err)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", "com."+orgName+"."+appName+".plist")
	plist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plist), "com.apimgr.quotes") || !strings.Contains(string(plist), GetBinaryPath()) {
		t.Fatalf("user launchd plist missing service metadata: %s", plist)
	}
	if err := uninstallLaunchd(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatalf("uninstall left the user launchd plist behind: %v", err)
	}
	commands, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"systemctl: --user daemon-reload", "systemctl: --user enable quotes", "systemctl: --user start quotes", "systemctl: --user is-active quotes", "systemctl: --user is-enabled quotes", "systemctl: --user show --property=MainPID --value quotes", "systemctl: --user stop quotes", "systemctl: --user restart quotes", "systemctl: --user reload quotes", "systemctl: --user disable quotes", "launchctl: load -w", "launchctl: unload -w"} {
		if !strings.Contains(string(commands), expected) {
			t.Errorf("command log lacks %q:\n%s", expected, commands)
		}
	}
}
