package service

import (
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/apimgr/quotes/src/common/i18n"
)

const (
	appName = "quotes"
	orgName = "apimgr"
)

var serviceManagerDetection = DetectServiceManager
var serviceLanguage = "en"

func SetLanguage(language string) {
	if normalized := i18n.Normalize(language); normalized != "" {
		serviceLanguage = normalized
		return
	}
	serviceLanguage = "en"
}

func serviceText(key string) string {
	return i18n.Translate(serviceLanguage, "cli.server.service."+key)
}

func serviceTextFormat(key string, values map[string]string) string {
	return i18n.Format(serviceLanguage, "cli.server.service."+key, values)
}

// ServiceType represents the type of service manager
type ServiceType int

const (
	ServiceUnknown ServiceType = iota
	ServiceSystemd
	ServiceOpenRC
	ServiceRunit
	ServiceS6
	ServiceSysV
	ServiceLaunchd
	ServiceWindows
	ServiceBSDRC
)

// DetectServiceManager detects the system's service manager
func DetectServiceManager() ServiceType {
	switch runtime.GOOS {
	case "linux":
		// Check for systemd
		if _, err := os.Stat("/run/systemd/system"); err == nil {
			return ServiceSystemd
		}
		if _, err := os.Stat("/sbin/openrc-run"); err == nil {
			if _, runErr := os.Stat("/run/openrc"); runErr == nil {
				return ServiceOpenRC
			}
		}
		// Check for runit
		if _, err := os.Stat("/run/runit"); err == nil {
			return ServiceRunit
		}
		if _, err := os.Stat("/etc/runit"); err == nil {
			return ServiceRunit
		}
		if _, err := exec.LookPath("sv"); err == nil {
			return ServiceRunit
		}
		if _, err := exec.LookPath("s6-svc"); err == nil {
			if processRunning("s6-svscan") {
				return ServiceS6
			}
		}
		if _, err := os.Stat("/etc/init.d"); err == nil {
			if _, err := exec.LookPath("systemctl"); err == nil {
				return ServiceUnknown
			}
			if _, err := exec.LookPath("update-rc.d"); err == nil {
				return ServiceSysV
			}
			if _, err := exec.LookPath("chkconfig"); err == nil {
				return ServiceSysV
			}
		}
		return ServiceUnknown

	case "darwin":
		return ServiceLaunchd

	case "windows":
		return ServiceWindows

	case "freebsd", "openbsd", "netbsd":
		return ServiceBSDRC

	default:
		return ServiceUnknown
	}
}

// Install installs the service for the detected service manager
func Install() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return installSystemd()
	case ServiceOpenRC:
		return installOpenRC()
	case ServiceRunit:
		return installRunit()
	case ServiceS6:
		return installS6()
	case ServiceSysV:
		return installSysV()
	case ServiceLaunchd:
		return installLaunchd()
	case ServiceWindows:
		return installWindows()
	case ServiceBSDRC:
		return installBSDRC()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Uninstall removes the service
func Uninstall() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return uninstallSystemd()
	case ServiceOpenRC:
		return uninstallOpenRC()
	case ServiceRunit:
		return uninstallRunit()
	case ServiceS6:
		return uninstallS6()
	case ServiceSysV:
		return uninstallSysV()
	case ServiceLaunchd:
		return uninstallLaunchd()
	case ServiceWindows:
		return uninstallWindows()
	case ServiceBSDRC:
		return uninstallBSDRC()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// RequiresElevation reports whether a system-manager operation must be re-executed as root/admin.
func RequiresElevation(action string) bool {
	if IsElevated() || action == "help" {
		return false
	}
	switch serviceManagerDetection() {
	case ServiceSystemd:
		_, err := os.Stat(filepath.Join("/etc/systemd/system", appName+".service"))
		return err == nil || (action == "install" && CanEscalate())
	case ServiceLaunchd:
		_, err := os.Stat(filepath.Join("/Library/LaunchDaemons", "com."+orgName+"."+appName+".plist"))
		return err == nil || (action == "install" && CanEscalate())
	case ServiceWindows:
		return windowsServiceInstalled()
	default:
		return true
	}
}

func windowsServiceInstalled() bool {
	output, err := exec.Command("sc.exe", "query", appName).CombinedOutput()
	return err == nil && strings.Contains(string(output), "STATE")
}

// Disable stops the service and removes it from automatic startup while preserving its files.
func Disable() error {
	if err := Stop(); err != nil {
		return err
	}
	switch serviceManagerDetection() {
	case ServiceSystemd:
		return systemctl("disable", appName).Run()
	case ServiceOpenRC:
		return exec.Command("rc-update", "del", appName, "default").Run()
	case ServiceRunit:
		linkPath := filepath.Join("/var/service", appName)
		if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err != nil {
			return err
		}
		serviceDir := filepath.Join(scanDir, appName)
		_ = exec.Command("s6-svc", "-d", serviceDir).Run()
		if err := os.Remove(serviceDir); err != nil && !os.IsNotExist(err) {
			return err
		}
		return exec.Command("s6-svscanctl", "-a", scanDir).Run()
	case ServiceSysV:
		if _, err := exec.Command("update-rc.d", "-f", appName, "remove").Output(); err == nil {
			return nil
		}
		return exec.Command("chkconfig", "--del", appName).Run()
	case ServiceLaunchd:
		return exec.Command("launchctl", "disable", launchdDomain()+"/com."+orgName+"."+appName).Run()
	case ServiceWindows:
		return exec.Command("sc.exe", "config", appName, "start=", "disabled").Run()
	case ServiceBSDRC:
		if _, err := exec.LookPath("sysrc"); err == nil {
			return exec.Command("sysrc", appName+"_enable=NO").Run()
		}
		return setBSDConfig(appName+"_enable", "NO")
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Status returns the service installation state, runtime state, auto-start state, and PID.
func Status() (installed, state, autoStart, pid string) {
	manager := serviceManagerDetection()
	installed, state, autoStart, pid = "not installed", "stopped", "disabled", ""
	var active, enabled, process string
	running := false
	switch manager {
	case ServiceSystemd:
		activeBytes, activeErr := systemctl("is-active", appName).Output()
		active, running = string(activeBytes), activeErr == nil
		enabledBytes, _ := systemctl("is-enabled", appName).Output()
		enabled = string(enabledBytes)
		processBytes, _ := systemctl("show", "--property=MainPID", "--value", appName).Output()
		process = string(processBytes)
		unitPath := filepath.Join("/etc/systemd/system", appName+".service")
		if _, err := os.Stat(unitPath); os.IsNotExist(err) && !isPrivileged() {
			if home, homeErr := os.UserHomeDir(); homeErr == nil {
				unitPath = filepath.Join(home, ".config", "systemd", "user", appName+".service")
			}
		}
		if _, err := os.Stat(unitPath); err == nil {
			installed = "installed"
		}
	case ServiceOpenRC:
		activeBytes, activeErr := exec.Command("rc-service", appName, "status").CombinedOutput()
		active, running = string(activeBytes), activeErr == nil
		enabledBytes, _ := exec.Command("rc-update", "show", "default").Output()
		enabled = string(enabledBytes)
		if _, err := os.Stat(filepath.Join("/etc/init.d", appName)); err == nil {
			installed = "installed"
		}
	case ServiceRunit:
		activeBytes, activeErr := exec.Command("sv", "status", appName).CombinedOutput()
		active, running = string(activeBytes), activeErr == nil
		if _, err := os.Lstat(filepath.Join("/var/service", appName)); err == nil {
			installed, autoStart = "installed", "enabled"
		}
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err == nil {
			serviceDir := filepath.Join(scanDir, appName)
			activeBytes, activeErr := exec.Command("s6-svstat", serviceDir).CombinedOutput()
			active, running = string(activeBytes), activeErr == nil && strings.Contains(string(activeBytes), "up")
			if _, err := os.Lstat(serviceDir); err == nil {
				installed, autoStart = "installed", "enabled"
			}
		}
	case ServiceSysV:
		activeBytes, activeErr := exec.Command("service", appName, "status").CombinedOutput()
		active, running = string(activeBytes), activeErr == nil
		if _, err := os.Stat(filepath.Join("/etc/init.d", appName)); err == nil {
			installed = "installed"
		}
	case ServiceLaunchd:
		label := "com." + orgName + "." + appName
		activeBytes, activeErr := exec.Command("launchctl", "list", label).CombinedOutput()
		active = string(activeBytes)
		running = activeErr == nil && !strings.Contains(string(activeBytes), "Could not find service")
		fields := strings.Fields(string(activeBytes))
		if len(fields) > 0 && fields[0] != "-" {
			process = fields[0]
		}
		plistPath := installedLaunchdPlistPath()
		if _, err := os.Stat(plistPath); err == nil {
			installed, autoStart = "installed", "enabled"
		}
	case ServiceWindows:
		activeBytes, _ := exec.Command("sc.exe", "query", appName).CombinedOutput()
		active = string(activeBytes)
		if strings.Contains(string(active), "STATE") {
			installed = "installed"
		}
	case ServiceBSDRC:
		activeBytes, activeErr := exec.Command("service", appName, "status").CombinedOutput()
		active, running = string(activeBytes), activeErr == nil
		if data, err := os.ReadFile("/etc/rc.conf"); err == nil && strings.Contains(string(data), appName+`_enable="YES"`) {
			enabled = "enabled"
		}
		if _, err := os.Stat(filepath.Join("/usr/local/etc/rc.d", appName)); err == nil {
			installed = "installed"
		}
	default:
		return "unsupported", "unknown", "unknown", ""
	}
	text := strings.ToLower(string(active))
	if running || strings.Contains(text, "running") || strings.Contains(text, "active") || strings.Contains(text, "up") {
		state = "running"
	}
	if strings.Contains(text, "enabled") || strings.Contains(text, "default") || strings.Contains(text, "started") {
		autoStart = "enabled"
	}
	if strings.Contains(strings.ToLower(string(enabled)), "enabled") || strings.Contains(string(enabled), appName) {
		autoStart = "enabled"
	}
	if value := strings.TrimSpace(string(process)); value != "" && value != "0" {
		pid = value
	}
	return
}

func installOpenRC() error {
	servicePath := filepath.Join("/etc/init.d", appName)
	binaryPath := GetBinaryPath()
	content := fmt.Sprintf(`#!/sbin/openrc-run
name="%s"
description="%s service"
command="%s"
command_args=""
command_background=true
pidfile="/var/run/%s-%s.pid"
output_log="/var/log/%s/%s/server.log"
error_log="/var/log/%s/%s/error.log"
depend() { need net; after firewall; use dns logger; }
start_pre() {
    checkpath -d -m 0755 /var/run/%s
    checkpath -d -m 0755 /var/log/%s
    checkpath -d -m 0755 -o %s:%s /var/run/%s/%s
    checkpath -d -m 0755 -o %s:%s /var/log/%s/%s
}
`, appName, appName, binaryPath, orgName, appName, orgName, appName, orgName, appName, orgName, orgName, appName, appName, orgName, appName, appName, appName, orgName, appName)
	if err := os.WriteFile(servicePath, []byte(content), 0755); err != nil {
		return fmt.Errorf("write OpenRC service: %w", err)
	}
	if err := exec.Command("rc-update", "add", appName, "default").Run(); err != nil {
		return fmt.Errorf("enable OpenRC service: %w", err)
	}
	return nil
}

func uninstallOpenRC() error {
	_ = exec.Command("rc-service", appName, "stop").Run()
	_ = exec.Command("rc-update", "del", appName, "default").Run()
	if err := os.Remove(filepath.Join("/etc/init.d", appName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove OpenRC service: %w", err)
	}
	return nil
}

func installSysV() error {
	binaryPath := GetBinaryPath()
	servicePath := filepath.Join("/etc/init.d", appName)
	content := fmt.Sprintf(`#!/bin/sh
### BEGIN INIT INFO
# Provides:          %s
# Required-Start:    $network $remote_fs $syslog
# Required-Stop:     $network $remote_fs $syslog
# Default-Start:     2 3 4 5
# Default-Stop:      0 1 6
# Short-Description: Quotes service
### END INIT INFO
NAME=%s
DAEMON=%s
DAEMON_USER=%s
PIDFILE=/var/run/%s-%s.pid
LOGFILE=/var/log/%s/%s/server.log
case "$1" in
  start)
    echo "Starting $NAME..."
    mkdir -p /var/run/%s /var/log/%s/%s
    chown -R "$DAEMON_USER:$DAEMON_USER" /var/run/%s/%s /var/log/%s/%s
    start-stop-daemon --start --quiet --background --make-pidfile --pidfile "$PIDFILE" --exec "$DAEMON" --no-close >> "$LOGFILE" 2>&1
    ;;
  stop) start-stop-daemon --stop --quiet --pidfile "$PIDFILE" --retry 30; rm -f "$PIDFILE" ;;
  restart) "$0" stop; sleep 1; "$0" start ;;
  status) if [ -f "$PIDFILE" ] && kill -0 "$(cat "$PIDFILE")" 2>/dev/null; then echo "$NAME is running (pid $(cat "$PIDFILE"))"; exit 0; else echo "$NAME is stopped"; exit 3; fi ;;
  *) echo "Usage: $0 {start|stop|restart|status}" >&2; exit 2 ;;
esac
`, appName, appName, binaryPath, appName, orgName, appName, orgName, appName, orgName, orgName, appName, orgName, appName, orgName, appName)
	if err := os.WriteFile(servicePath, []byte(content), 0755); err != nil {
		return fmt.Errorf("write SysV service: %w", err)
	}
	if _, err := exec.Command("update-rc.d", appName, "defaults").Output(); err != nil {
		if err := exec.Command("chkconfig", "--add", appName).Run(); err != nil {
			return fmt.Errorf("enable SysV service: %w", err)
		}
	}
	return nil
}

func uninstallSysV() error {
	_ = exec.Command("service", appName, "stop").Run()
	if _, err := exec.Command("update-rc.d", "-f", appName, "remove").Output(); err != nil {
		_ = exec.Command("chkconfig", "--del", appName).Run()
	}
	if err := os.Remove(filepath.Join("/etc/init.d", appName)); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove SysV service: %w", err)
	}
	return nil
}

func installS6() error {
	scanDir, err := findS6ScanDir()
	if err != nil {
		return err
	}
	serviceDir := filepath.Join("/etc/s6/sv", appName)
	if err := os.MkdirAll(filepath.Join(serviceDir, "log"), 0755); err != nil {
		return err
	}
	logDir := filepath.Join("/var/log", orgName, appName)
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return err
	}
	if isPrivileged() {
		if err := exec.Command("chown", appName+":"+appName, logDir).Run(); err != nil {
			return fmt.Errorf("assign s6 log ownership: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "run"), []byte("#!/bin/sh\nexec "+GetBinaryPath()+" 2>&1\n"), 0755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "log", "run"), []byte("#!/bin/sh\nexec s6-log n10 s1000000 /var/log/"+orgName+"/"+appName+"\n"), 0755); err != nil {
		return err
	}
	link := filepath.Join(scanDir, appName)
	if err := os.Symlink(serviceDir, link); err != nil {
		if !os.IsExist(err) {
			return err
		}
		current, readErr := os.Readlink(link)
		if readErr != nil || current != serviceDir {
			return fmt.Errorf("s6 service link already points elsewhere")
		}
	}
	return exec.Command("s6-svscanctl", "-a", scanDir).Run()
}

func uninstallS6() error {
	if err := Disable(); err != nil {
		return err
	}
	return os.RemoveAll(filepath.Join("/etc/s6/sv", appName))
}

func processRunning(name string) bool {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		if _, err := strconv.Atoi(entry.Name()); err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
		if err == nil && strings.Contains(strings.ReplaceAll(string(data), "\x00", " "), name) {
			return true
		}
	}
	return false
}

func findS6ScanDir() (string, error) {
	entries, err := os.ReadDir("/proc")
	if err == nil {
		for _, entry := range entries {
			if !entry.IsDir() {
				continue
			}
			if _, convErr := strconv.Atoi(entry.Name()); convErr != nil {
				continue
			}
			data, readErr := os.ReadFile(filepath.Join("/proc", entry.Name(), "cmdline"))
			if readErr != nil {
				continue
			}
			args := strings.Split(string(data), "\x00")
			if len(args) > 1 && strings.Contains(args[0], "s6-svscan") && args[1] != "" {
				return args[1], nil
			}
		}
	}
	if _, err := os.Stat("/run/service"); err == nil {
		return "/run/service", nil
	}
	return "", fmt.Errorf("could not locate the active s6 scan directory")
}

// GetBinaryPath returns the path where the binary should be installed
func GetBinaryPath() string {
	path, err := os.Executable()
	if err != nil {
		return ""
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return absolute
}

// installSystemd creates systemd service file
func installSystemd() error {
	binaryPath := GetBinaryPath()
	if !isPrivileged() {
		account, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		unitDir := filepath.Join(account, ".config", "systemd", "user")
		if err := os.MkdirAll(unitDir, 0755); err != nil {
			return err
		}
		unit := fmt.Sprintf("[Unit]\nDescription=Quotes API Server\nAfter=network-online.target\n\n[Service]\nType=simple\nExecStart=%s\nRestart=on-failure\nRestartSec=5\n\n[Install]\nWantedBy=default.target\n", binaryPath)
		if err := os.WriteFile(filepath.Join(unitDir, appName+".service"), []byte(unit), 0644); err != nil {
			return err
		}
		if err := systemctl("daemon-reload").Run(); err != nil {
			return fmt.Errorf("reload user systemd: %w", err)
		}
		return systemctl("enable", appName).Run()
	}

	serviceContent := fmt.Sprintf(`[Unit]
Description=Quotes API Server
Documentation=https://quotes.apimgr.us
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
ExecStart=%s
ExecReload=/bin/kill -HUP $MAINPID
Restart=on-failure
RestartSec=5s
LimitNOFILE=65535

# Security hardening
ProtectSystem=true
ProtectHome=read-only
PrivateTmp=true
ExecStartPre=+/usr/bin/install -d -m 0755 /etc/%s/%s /var/lib/%s/%s /var/cache/%s/%s /var/log/%s/%s /var/run/%s/%s
ReadWritePaths=-/etc/%s/%s
ReadWritePaths=-/var/lib/%s/%s
ReadWritePaths=-/var/cache/%s/%s
ReadWritePaths=-/var/log/%s/%s
ReadWritePaths=-/var/run/%s/%s
ReadWritePaths=-/mnt/Backups/%s/%s

[Install]
WantedBy=multi-user.target
`, binaryPath,
		orgName, appName, orgName, appName, orgName, appName, orgName, appName, orgName, appName,
		orgName, appName, orgName, appName, orgName, appName, orgName, appName, orgName, appName, orgName, appName)

	servicePath := fmt.Sprintf("/etc/systemd/system/%s.service", appName)

	// Create directories
	dirs := []string{
		fmt.Sprintf("/var/lib/%s/%s", orgName, appName),
		fmt.Sprintf("/var/log/%s/%s", orgName, appName),
		fmt.Sprintf("/etc/%s/%s", orgName, appName),
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Write service file
	if err := os.WriteFile(servicePath, []byte(serviceContent), 0644); err != nil {
		return fmt.Errorf("failed to write service file: %w", err)
	}

	// Reload systemd
	if err := exec.Command("systemctl", "daemon-reload").Run(); err != nil {
		return fmt.Errorf("failed to reload systemd: %w", err)
	}

	// Enable service
	if err := exec.Command("systemctl", "enable", appName).Run(); err != nil {
		return fmt.Errorf("failed to enable service: %w", err)
	}

	fmt.Println(serviceTextFormat("installed_path", map[string]string{"path": servicePath}))
	fmt.Println(serviceTextFormat("binary_installed_path", map[string]string{"path": binaryPath}))
	fmt.Println()
	fmt.Println(serviceText("start_service"))
	fmt.Println(serviceTextFormat("systemctl_start", map[string]string{"app_name": appName}))
	fmt.Println()
	fmt.Println(serviceText("check_status"))
	fmt.Println(serviceTextFormat("systemctl_status", map[string]string{"app_name": appName}))

	return nil
}

// uninstallSystemd removes systemd service
func uninstallSystemd() error {
	servicePath := fmt.Sprintf("/etc/systemd/system/%s.service", appName)
	if !isPrivileged() {
		if home, err := os.UserHomeDir(); err == nil {
			servicePath = filepath.Join(home, ".config", "systemd", "user", appName+".service")
		}
	}

	// Stop service if running
	_ = systemctl("stop", appName).Run()

	// Disable service
	_ = systemctl("disable", appName).Run()

	// Remove service file
	if err := os.Remove(servicePath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove service file: %w", err)
	}

	// Reload systemd
	_ = systemctl("daemon-reload").Run()

	fmt.Println(serviceTextFormat("uninstalled_path", map[string]string{"path": servicePath}))
	return nil
}

func systemctl(args ...string) *exec.Cmd {
	if isPrivileged() || systemdUnitInstalled() {
		return exec.Command("systemctl", args...)
	}
	return exec.Command("systemctl", append([]string{"--user"}, args...)...)
}

func systemdUnitInstalled() bool {
	_, err := os.Stat(filepath.Join("/etc/systemd/system", appName+".service"))
	return err == nil
}

// installRunit creates runit service
func installRunit() error {
	svDir := fmt.Sprintf("/etc/sv/%s", appName)
	binaryPath := GetBinaryPath()

	// Create service directory
	if err := os.MkdirAll(svDir, 0755); err != nil {
		return fmt.Errorf("failed to create service directory: %w", err)
	}

	runScript := fmt.Sprintf(`#!/bin/sh
exec %s 2>&1
`, binaryPath)

	runPath := filepath.Join(svDir, "run")
	if err := os.WriteFile(runPath, []byte(runScript), 0755); err != nil {
		return fmt.Errorf("failed to write run script: %w", err)
	}

	// Create log directory
	logDir := filepath.Join(svDir, "log")
	if err := os.MkdirAll(logDir, 0755); err != nil {
		return fmt.Errorf("failed to create log directory: %w", err)
	}

	serviceLogDir := filepath.Join("/var/log", orgName, appName)
	if err := os.MkdirAll(serviceLogDir, 0750); err != nil {
		return err
	}
	if isPrivileged() {
		if err := exec.Command("chown", appName+":"+appName, serviceLogDir).Run(); err != nil {
			return fmt.Errorf("assign runit log ownership: %w", err)
		}
	}
	logRunScript := "#!/bin/sh\nexec svlogd -tt " + serviceLogDir + "\n"
	logRunPath := filepath.Join(logDir, "run")
	if err := os.WriteFile(logRunPath, []byte(logRunScript), 0755); err != nil {
		return fmt.Errorf("failed to write log run script: %w", err)
	}

	// Link to service directory
	linkPath := fmt.Sprintf("/var/service/%s", appName)
	if err := os.Symlink(svDir, linkPath); err != nil {
		if !os.IsExist(err) {
			return fmt.Errorf("link runit service: %w", err)
		}
		current, readErr := os.Readlink(linkPath)
		if readErr != nil || current != svDir {
			return fmt.Errorf("runit service link already points elsewhere")
		}
	}

	fmt.Println(serviceTextFormat("runit_installed", map[string]string{"path": svDir}))
	return nil
}

// uninstallRunit removes runit service
func uninstallRunit() error {
	svDir := fmt.Sprintf("/etc/sv/%s", appName)
	linkPath := fmt.Sprintf("/var/service/%s", appName)

	// Stop service
	_ = exec.Command("sv", "stop", appName).Run()

	// Remove link
	if err := os.Remove(linkPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove runit service link: %w", err)
	}

	// Remove service directory
	if err := os.RemoveAll(svDir); err != nil {
		return fmt.Errorf("remove runit service directory: %w", err)
	}

	fmt.Println(serviceText("runit_uninstalled"))
	return nil
}

// installLaunchd creates macOS launchd plist
func installLaunchd() error {
	binaryPath := GetBinaryPath()
	plistPath := launchdPlistPath()
	label := "com." + orgName + "." + appName
	logDir := filepath.Join(os.Getenv("HOME"), "Library", "Logs", orgName, appName)
	if isPrivileged() {
		logDir = filepath.Join("/var", "log", orgName, appName)
	}

	plistContent := fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>Label</key>
    <string>%s</string>
    <key>ProgramArguments</key>
    <array>
        <string>%s</string>
    </array>
    <key>RunAtLoad</key>
    <true/>
    <key>KeepAlive</key>
    <true/>
    <key>StandardErrorPath</key>
    <string>%s/stderr.log</string>
    <key>StandardOutPath</key>
    <string>%s/stdout.log</string>
</dict>
</plist>
`, label, binaryPath, logDir, logDir)

	// Create directories
	dirs := []string{filepath.Dir(plistPath), logDir}
	if isPrivileged() {
		dirs = append(dirs, filepath.Join("/Library", "Application Support", orgName, appName))
	}
	for _, dir := range dirs {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return fmt.Errorf("failed to create directory %s: %w", dir, err)
		}
	}

	// Write plist file
	if err := os.WriteFile(plistPath, []byte(plistContent), 0644); err != nil {
		return fmt.Errorf("failed to write plist file: %w", err)
	}

	if isPrivileged() {
		fmt.Println(serviceTextFormat("launchdaemon_installed", map[string]string{"path": plistPath}))
	} else {
		fmt.Println(serviceTextFormat("launchagent_installed", map[string]string{"path": plistPath}))
	}
	fmt.Println()
	fmt.Println(serviceText("load_service"))
	if isPrivileged() {
		fmt.Println(serviceTextFormat("launchctl_load_sudo", map[string]string{"path": plistPath}))
	} else {
		fmt.Println(serviceTextFormat("launchctl_load", map[string]string{"path": plistPath}))
	}

	return launchctlLoad(plistPath)
}

// uninstallLaunchd removes macOS launchd plist
func uninstallLaunchd() error {
	plistPath := launchdPlistPath()

	// Unload if installed
	if _, err := os.Stat(plistPath); err == nil {
		if err := launchctlUnload(plistPath); err != nil {
			return fmt.Errorf("unload launchd service: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return err
	}

	// Remove plist
	if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove plist file: %w", err)
	}

	fmt.Println(serviceText("launchd_uninstalled"))
	return nil
}

func launchdPlistPath() string {
	if !isPrivileged() {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, "Library", "LaunchAgents", "com."+orgName+"."+appName+".plist")
		}
	}
	return filepath.Join("/Library/LaunchDaemons", "com."+orgName+"."+appName+".plist")
}

func installedLaunchdPlistPath() string {
	systemPath := filepath.Join("/Library/LaunchDaemons", "com."+orgName+"."+appName+".plist")
	if _, err := os.Stat(systemPath); err == nil {
		return systemPath
	}
	return launchdPlistPath()
}

func launchctlLoad(plistPath string) error {
	args := []string{"load", "-w", plistPath}
	if isPrivileged() {
		args = []string{"load", plistPath}
	}
	return exec.Command("launchctl", args...).Run()
}

func launchctlUnload(plistPath string) error {
	args := []string{"unload", "-w", plistPath}
	if isPrivileged() {
		args = []string{"unload", plistPath}
	}
	return exec.Command("launchctl", args...).Run()
}

func launchdDomain() string {
	if isPrivileged() {
		return "system"
	}
	account, err := user.Current()
	if err != nil {
		return "gui/0"
	}
	return "gui/" + account.Uid
}

// installWindows creates Windows service
func installWindows() error {
	if err := createWindowsService(); err != nil {
		return err
	}
	fmt.Println(serviceTextFormat("windows_installed", map[string]string{"app_name": appName}))
	fmt.Println()
	fmt.Println(serviceText("windows_start"))
	fmt.Println(serviceTextFormat("windows_sc_start", map[string]string{"app_name": appName}))

	return nil
}

// uninstallWindows removes Windows service
func uninstallWindows() error {
	// Stop service
	_ = exec.Command("sc.exe", "stop", appName).Run()

	// Delete service
	if err := exec.Command("sc.exe", "delete", appName).Run(); err != nil {
		return fmt.Errorf("failed to delete Windows service: %w", err)
	}

	fmt.Println(serviceTextFormat("windows_uninstalled", map[string]string{"app_name": appName}))
	return nil
}

// installBSDRC creates BSD rc.d script
func installBSDRC() error {
	binaryPath := GetBinaryPath()
	rcPath := fmt.Sprintf("/usr/local/etc/rc.d/%s", appName)

	rcContent := fmt.Sprintf(`#!/bin/sh

# PROVIDE: %s
# REQUIRE: NETWORKING
# KEYWORD: shutdown

. /etc/rc.subr

name="%s"
rcvar="%s_enable"
pidfile="/var/run/%s-%s.pid"
command="/usr/sbin/daemon"
command_args="-P ${pidfile} -r -f %s"
start_precmd="%s_prestart"

%s_prestart()
{
    install -d -m 0755 /var/run/%s/%s /var/log/%s/%s
}

load_rc_config $name
: ${%s_enable:="NO"}

run_rc_command "$1"
`, appName, appName, appName, orgName, appName, binaryPath, appName, appName, orgName, appName, orgName, appName, appName)

	if err := os.WriteFile(rcPath, []byte(rcContent), 0755); err != nil {
		return fmt.Errorf("failed to write rc.d script: %w", err)
	}
	if _, err := exec.LookPath("sysrc"); err == nil {
		if err := exec.Command("sysrc", appName+"_enable=YES").Run(); err != nil {
			return fmt.Errorf("enable BSD service at boot: %w", err)
		}
	} else if err := setBSDConfig(appName+"_enable", "YES"); err != nil {
		return err
	}

	fmt.Println(serviceTextFormat("bsd_installed", map[string]string{"path": rcPath}))
	fmt.Println()
	fmt.Println(serviceText("bsd_start"))
	fmt.Println(serviceTextFormat("bsd_service_start", map[string]string{"app_name": appName}))

	return nil
}

// uninstallBSDRC removes BSD rc.d script
func uninstallBSDRC() error {
	rcPath := fmt.Sprintf("/usr/local/etc/rc.d/%s", appName)

	// Stop service
	_ = exec.Command("service", appName, "stop").Run()
	if _, err := exec.LookPath("sysrc"); err == nil {
		_ = exec.Command("sysrc", appName+"_enable=NO").Run()
	} else {
		_ = setBSDConfig(appName+"_enable", "NO")
	}

	// Remove script
	if err := os.Remove(rcPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("failed to remove rc.d script: %w", err)
	}

	fmt.Println(serviceText("bsd_uninstalled"))
	return nil
}

func setBSDConfig(key, value string) error {
	const configPath = "/etc/rc.conf"
	content, err := os.ReadFile(configPath)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
	prefix := key + "="
	replacement := key + `="` + value + `"`
	found := false
	for index, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), prefix) {
			lines[index], found = replacement, true
		}
	}
	if !found {
		lines = append(lines, replacement)
	}
	tmp, err := os.CreateTemp(filepath.Dir(configPath), ".rc.conf-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := tmp.Chmod(0644); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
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
	return os.Rename(name, configPath)
}

// Start starts the service
func Start() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return systemctl("start", appName).Run()
	case ServiceOpenRC:
		return exec.Command("rc-service", appName, "start").Run()
	case ServiceRunit:
		return exec.Command("sv", "start", appName).Run()
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err != nil {
			return err
		}
		return exec.Command("s6-svc", "-u", filepath.Join(scanDir, appName)).Run()
	case ServiceSysV:
		return exec.Command("service", appName, "start").Run()
	case ServiceLaunchd:
		return launchctlLoad(launchdPlistPath())
	case ServiceWindows:
		return exec.Command("sc.exe", "start", appName).Run()
	case ServiceBSDRC:
		return exec.Command("service", appName, "start").Run()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Stop stops the service
func Stop() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return systemctl("stop", appName).Run()
	case ServiceOpenRC:
		return exec.Command("rc-service", appName, "stop").Run()
	case ServiceRunit:
		return exec.Command("sv", "stop", appName).Run()
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err != nil {
			return err
		}
		return exec.Command("s6-svc", "-d", filepath.Join(scanDir, appName)).Run()
	case ServiceSysV:
		return exec.Command("service", appName, "stop").Run()
	case ServiceLaunchd:
		return launchctlUnload(launchdPlistPath())
	case ServiceWindows:
		return exec.Command("sc.exe", "stop", appName).Run()
	case ServiceBSDRC:
		return exec.Command("service", appName, "stop").Run()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Restart restarts the service
func Restart() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return systemctl("restart", appName).Run()
	case ServiceOpenRC:
		pidFile := filepath.Join("/var/run", orgName, appName, appName+".pid")
		previousPID, _ := os.ReadFile(pidFile)
		err := exec.Command("rc-service", appName, "restart").Run()
		if err == nil {
			return nil
		}

		// OpenRC can report a failed restart after the service has already
		// stopped and started successfully. Confirm that the server itself
		// now has a different PID and is active before reporting success.
		newPID, readErr := os.ReadFile(pidFile)
		if readErr == nil && strings.TrimSpace(string(previousPID)) != "" &&
			strings.TrimSpace(string(newPID)) != strings.TrimSpace(string(previousPID)) {
			statusErr := exec.Command("rc-service", appName, "status").Run()
			if statusErr == nil {
				return nil
			}
		}
		return err
	case ServiceRunit:
		return exec.Command("sv", "restart", appName).Run()
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err != nil {
			return err
		}
		return exec.Command("s6-svc", "-r", filepath.Join(scanDir, appName)).Run()
	case ServiceSysV:
		return exec.Command("service", appName, "restart").Run()
	case ServiceLaunchd:
		if err := Stop(); err != nil {
			return fmt.Errorf("stop launchd service before restart: %w", err)
		}
		return Start()
	case ServiceWindows:
		if err := exec.Command("sc.exe", "stop", appName).Run(); err != nil {
			return fmt.Errorf("stop Windows service before restart: %w", err)
		}
		return exec.Command("sc.exe", "start", appName).Run()
	case ServiceBSDRC:
		return exec.Command("service", appName, "restart").Run()
	default:
		return fmt.Errorf("unsupported service manager")
	}
}

// Reload sends reload signal to the service
func Reload() error {
	serviceType := serviceManagerDetection()

	switch serviceType {
	case ServiceSystemd:
		return systemctl("reload", appName).Run()
	case ServiceOpenRC:
		return exec.Command("rc-service", appName, "reload").Run()
	case ServiceRunit:
		return exec.Command("sv", "hup", appName).Run()
	case ServiceS6:
		scanDir, err := findS6ScanDir()
		if err != nil {
			return err
		}
		return exec.Command("s6-svc", "-h", filepath.Join(scanDir, appName)).Run()
	case ServiceSysV:
		return Restart()
	default:
		// For others, restart is the fallback
		return Restart()
	}
}
