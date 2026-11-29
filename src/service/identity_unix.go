//go:build linux || darwin || freebsd || openbsd || netbsd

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
	"syscall"
)

var reservedSystemIDs = map[int]bool{
	101: true, 102: true, 103: true, 104: true, 105: true, 106: true, 107: true, 108: true, 109: true, 110: true,
	170: true, 171: true, 172: true, 173: true, 174: true, 175: true, 176: true, 177: true, 178: true, 179: true,
	980: true, 981: true, 982: true, 983: true, 984: true, 985: true, 986: true, 987: true, 988: true, 989: true,
	990: true, 991: true, 992: true, 993: true, 994: true, 995: true, 996: true, 997: true, 998: true, 999: true, 65534: true,
}

var effectiveUID = os.Geteuid

// PrepareRuntimeIdentity creates the dedicated service identity when started as root,
// transfers the configured writable paths to it, and drops supplementary groups and UID/GID.
func PrepareRuntimeIdentity(paths ...string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	dataDir := ""
	if len(paths) > 1 {
		dataDir = paths[1]
	}
	account, err := ensureServiceAccount(dataDir)
	if err != nil {
		return err
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil {
		return fmt.Errorf("invalid service UID: %w", err)
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil {
		return fmt.Errorf("invalid service GID: %w", err)
	}
	for _, root := range paths {
		if root == "" {
			continue
		}
		if err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
			if walkErr != nil {
				if os.IsNotExist(walkErr) {
					return nil
				}
				return walkErr
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("service data path contains a symbolic link: %s", path)
			}
			return os.Chown(path, uid, gid)
		}); err != nil {
			return fmt.Errorf("assign service ownership to %s: %w", root, err)
		}
	}
	groupIDs, err := account.GroupIds()
	if err != nil {
		return fmt.Errorf("resolve service supplementary groups: %w", err)
	}
	groups := make([]int, 0, len(groupIDs))
	for _, raw := range groupIDs {
		if value, convErr := strconv.Atoi(raw); convErr == nil {
			groups = append(groups, value)
		}
	}
	if err := syscall.Setgroups(groups); err != nil {
		return fmt.Errorf("set service supplementary groups: %w", err)
	}
	if err := syscall.Setgid(gid); err != nil {
		return fmt.Errorf("drop to service GID: %w", err)
	}
	if err := syscall.Setuid(uid); err != nil {
		return fmt.Errorf("drop to service UID: %w", err)
	}
	return nil
}

// EnsureRuntimeAccount creates the service account before service files reference it.
func EnsureRuntimeAccount(dataDir string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	_, err := ensureServiceAccount(dataDir)
	return err
}

func isPrivileged() bool { return effectiveUID() == 0 }

func RunWindowsService(start func(<-chan struct{}) error) error { return start(nil) }

func createWindowsService() error {
	return fmt.Errorf("windows service installation is unavailable on this platform")
}

func IsElevated() bool { return isPrivileged() }

func CanEscalate() bool {
	if isPrivileged() {
		return true
	}
	if runtime.GOOS == "linux" || runtime.GOOS == "darwin" {
		if err := exec.Command("sudo", "-n", "true").Run(); err == nil {
			return true
		}
	}
	if runtime.GOOS != "darwin" {
		if err := exec.Command("doas", "-n", "true").Run(); err == nil {
			return true
		}
	}
	current, err := user.Current()
	if err != nil {
		return false
	}
	groups, err := current.GroupIds()
	if err != nil {
		return false
	}
	for _, id := range groups {
		group, lookupErr := user.LookupGroupId(id)
		if lookupErr != nil {
			continue
		}
		switch strings.ToLower(group.Name) {
		case "sudo", "wheel", "admin":
			return true
		}
	}
	return false
}

func ExecElevated(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command to run with elevated privileges")
	}
	commandName := "sudo"
	if runtime.GOOS != "darwin" {
		if _, err := exec.LookPath("doas"); err == nil {
			commandName = "doas"
		}
	}
	if _, err := exec.LookPath(commandName); err == nil {
		command := exec.Command(commandName, args...)
		command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
		return command.Run()
	}
	return fmt.Errorf("no supported privilege escalation command is available")
}

func ensureServiceAccount(dataDir string) (*user.User, error) {
	if dataDir != "" {
		if err := ensureServiceParent(filepath.Dir(dataDir)); err != nil {
			return nil, fmt.Errorf("prepare service data parent: %w", err)
		}
	}
	if account, err := user.Lookup(appName); err == nil {
		uid, uidErr := strconv.Atoi(account.Uid)
		gid, gidErr := strconv.Atoi(account.Gid)
		max := 899
		if runtime.GOOS == "darwin" {
			max = 399
		}
		if uidErr != nil || gidErr != nil || uid < 200 || uid > max || gid != uid || reservedSystemIDs[uid] {
			return nil, fmt.Errorf("existing %s service account must use a dedicated matching UID/GID in the safe range 200-%d", appName, max)
		}
		return account, nil
	}
	id, err := availableSystemID()
	if err != nil {
		return nil, err
	}
	home := serviceHomeDirectory()
	if err := os.MkdirAll(home, 0750); err != nil {
		return nil, fmt.Errorf("create service home: %w", err)
	}
	if err := createServiceAccount(id, home); err != nil {
		return nil, err
	}
	if dataDir != "" {
		if err := os.WriteFile(filepath.Join(dataDir, ".service-account-managed"), []byte(appName+"\n"), 0600); err != nil {
			return nil, fmt.Errorf("record managed service account: %w", err)
		}
	}
	account, err := user.Lookup(appName)
	if err != nil {
		return nil, fmt.Errorf("look up created service account: %w", err)
	}
	return account, nil
}

func ensureServiceParent(path string) error {
	if err := os.MkdirAll(path, 0755); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("service parent is not a real directory")
	}
	if err := os.Chmod(path, 0755); err != nil {
		return err
	}
	if os.Geteuid() == 0 {
		if err := os.Chown(path, 0, 0); err != nil {
			return err
		}
	}
	return nil
}

func availableSystemID() (int, error) {
	max := 899
	if runtime.GOOS == "darwin" {
		max = 399
	}
	for id := max; id >= 200; id-- {
		if reservedSystemIDs[id] {
			continue
		}
		if _, err := user.LookupId(strconv.Itoa(id)); err == nil {
			continue
		}
		if _, err := user.LookupGroupId(strconv.Itoa(id)); err == nil {
			continue
		}
		return id, nil
	}
	return 0, fmt.Errorf("no available service UID/GID in safe range")
}

func createServiceAccount(id int, home string) error {
	idText := strconv.Itoa(id)
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("groupadd"); err == nil {
			if err := exec.Command("groupadd", "--system", "--gid", idText, appName).Run(); err != nil {
				return fmt.Errorf("create service group: %w", err)
			}
			if err := exec.Command("useradd", "--system", "--uid", idText, "--gid", idText, "--home-dir", home, "--no-create-home", "--shell", "/sbin/nologin", "--comment", appName+" service account", appName).Run(); err != nil {
				return fmt.Errorf("create service account: %w", err)
			}
			return nil
		}
		if err := exec.Command("addgroup", "-S", "-g", idText, appName).Run(); err != nil {
			return fmt.Errorf("create BusyBox service group: %w", err)
		}
		if err := exec.Command("adduser", "-S", "-D", "-H", "-u", idText, "-G", appName, "-h", home, "-s", "/sbin/nologin", "-g", appName+" service account", appName).Run(); err != nil {
			return fmt.Errorf("create BusyBox service account: %w", err)
		}
	case "darwin":
		commands := [][]string{
			{"dscl", ".", "-create", "/Groups/" + appName}, {"dscl", ".", "-create", "/Groups/" + appName, "PrimaryGroupID", idText}, {"dscl", ".", "-create", "/Groups/" + appName, "Password", "*"},
			{"dscl", ".", "-create", "/Users/" + appName}, {"dscl", ".", "-create", "/Users/" + appName, "UniqueID", idText}, {"dscl", ".", "-create", "/Users/" + appName, "PrimaryGroupID", idText}, {"dscl", ".", "-create", "/Users/" + appName, "UserShell", "/usr/bin/false"}, {"dscl", ".", "-create", "/Users/" + appName, "RealName", appName + " service account"}, {"dscl", ".", "-create", "/Users/" + appName, "NFSHomeDirectory", home}, {"dscl", ".", "-create", "/Users/" + appName, "Password", "*"}, {"dscl", ".", "-create", "/Users/" + appName, "IsHidden", "1"},
		}
		for _, args := range commands {
			if err := exec.Command(args[0], args[1:]...).Run(); err != nil {
				return fmt.Errorf("create macOS service account: %w", err)
			}
		}
	case "freebsd", "openbsd", "netbsd":
		if err := exec.Command("pw", "groupadd", "-n", appName, "-g", idText).Run(); err != nil {
			return fmt.Errorf("create BSD service group: %w", err)
		}
		if err := exec.Command("pw", "useradd", "-n", appName, "-u", idText, "-g", idText, "-d", home, "-s", "/usr/sbin/nologin", "-c", appName+" service account").Run(); err != nil {
			return fmt.Errorf("create BSD service account: %w", err)
		}
	default:
		return fmt.Errorf("unsupported service account platform %s", runtime.GOOS)
	}
	return nil
}

func RemoveManagedServiceAccount(dataDir string) error {
	marker := filepath.Join(dataDir, ".service-account-managed")
	if _, err := os.Stat(marker); os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	if err := removeServiceAccount(); err != nil {
		return err
	}
	if err := os.RemoveAll(serviceHomeDirectory()); err != nil {
		return fmt.Errorf("remove service account home: %w", err)
	}
	return os.Remove(marker)
}

func serviceHomeDirectory() string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join("/usr/local/var", orgName, appName)
	case "freebsd", "openbsd", "netbsd":
		return filepath.Join("/var/db", orgName, appName)
	default:
		return filepath.Join("/var/lib", orgName, appName)
	}
}

func removeServiceAccount() error {
	if _, err := user.Lookup(appName); err != nil {
		return nil
	}
	switch runtime.GOOS {
	case "linux":
		if _, err := exec.LookPath("userdel"); err == nil {
			if err := exec.Command("userdel", appName).Run(); err != nil {
				return err
			}
		} else if err := exec.Command("deluser", appName).Run(); err != nil {
			return err
		}
		if _, err := user.LookupGroup(appName); err != nil {
			return nil
		}
		if _, err := exec.LookPath("groupdel"); err == nil {
			return exec.Command("groupdel", appName).Run()
		}
		return exec.Command("delgroup", appName).Run()
	case "darwin":
		if err := exec.Command("dscl", ".", "-delete", "/Users/"+appName).Run(); err != nil {
			return err
		}
		return exec.Command("dscl", ".", "-delete", "/Groups/"+appName).Run()
	case "freebsd", "openbsd", "netbsd":
		if err := exec.Command("pw", "userdel", "-n", appName).Run(); err != nil {
			return err
		}
		return exec.Command("pw", "groupdel", "-n", appName).Run()
	default:
		return fmt.Errorf("unsupported account removal platform %s", runtime.GOOS)
	}
}
