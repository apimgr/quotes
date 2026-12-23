package paths

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode"
)

var (
	ErrPathTraversal = errors.New("path traversal attempt detected")
	ErrInvalidPath   = errors.New("invalid path characters")
	ErrPathTooLong   = errors.New("path exceeds maximum length")

	validPathSegment = regexp.MustCompile(`^[a-z0-9_-]+$`)
	validFileSegment = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

const (
	OrgName     = "apimgr"
	ProjectName = "quotes"
)

type Directories struct {
	Config   string
	Data     string
	Cache    string
	Logs     string
	Backup   string
	PID      string
	SSL      string
	Security string
	Database string
}

type Overrides struct {
	Config   string
	Data     string
	Cache    string
	Logs     string
	Backup   string
	PID      string
	Database string
}

var (
	directoryMu         sync.RWMutex
	resolvedDirectories *Directories
)

func GetDirectories() Directories {
	directoryMu.RLock()
	if resolvedDirectories != nil {
		result := *resolvedDirectories
		directoryMu.RUnlock()
		return result
	}
	directoryMu.RUnlock()
	root := isPrivileged()
	home := homeDirectory()
	return directoriesForOS(ProjectName, runtime.GOOS, root, home, os.Getenv, IsRunningInContainer())
}

// Configure resolves process paths once, before any possible privilege drop.
func Configure(overrides Overrides) (Directories, error) {
	dirs := directoriesForOS(ProjectName, runtime.GOOS, isPrivileged(), homeDirectory(), os.Getenv, IsRunningInContainer())
	// Startup directory variables are resolved here so flags remain authoritative.
	if overrides.Config == "" {
		overrides.Config = os.Getenv("CONFIG_DIR")
	}
	if overrides.Data == "" {
		overrides.Data = os.Getenv("DATA_DIR")
	}
	if overrides.Logs == "" {
		overrides.Logs = os.Getenv("LOG_DIR")
	}
	if overrides.Backup == "" {
		overrides.Backup = os.Getenv("BACKUP_DIR")
	}
	if overrides.Database == "" {
		overrides.Database = os.Getenv("DATABASE_DIR")
	}
	for name, target := range map[string]*string{"--config": &dirs.Config, "--data": &dirs.Data, "--cache": &dirs.Cache, "--log": &dirs.Logs, "--backup": &dirs.Backup} {
		value := map[string]string{"--config": overrides.Config, "--data": overrides.Data, "--cache": overrides.Cache, "--log": overrides.Logs, "--backup": overrides.Backup}[name]
		if value == "" {
			continue
		}
		clean, err := SafeDirPath(value)
		if err != nil {
			return Directories{}, fmt.Errorf("invalid %s path: %w", name, err)
		}
		absolute, err := filepath.Abs(clean)
		if err != nil {
			return Directories{}, fmt.Errorf("resolve %s path: %w", name, err)
		}
		*target = absolute
	}
	if overrides.Data != "" {
		dirs.Database, dirs.Security = filepath.Join(dirs.Data, "db"), filepath.Join(dirs.Data, "security")
	}
	if overrides.Database != "" {
		clean, err := SafeDirPath(overrides.Database)
		if err != nil {
			return Directories{}, fmt.Errorf("invalid DATABASE_DIR path: %w", err)
		}
		dirs.Database, err = filepath.Abs(clean)
		if err != nil {
			return Directories{}, fmt.Errorf("resolve DATABASE_DIR path: %w", err)
		}
	}
	if overrides.Config != "" {
		dirs.SSL = filepath.Join(dirs.Config, "ssl")
	}
	if overrides.PID != "" {
		clean, err := SafeDirPath(overrides.PID)
		if err != nil {
			return Directories{}, fmt.Errorf("invalid --pid path: %w", err)
		}
		if filepath.Base(clean) == "." || filepath.Base(clean) == string(filepath.Separator) {
			return Directories{}, fmt.Errorf("invalid --pid file path")
		}
		dirs.PID, err = filepath.Abs(clean)
		if err != nil {
			return Directories{}, fmt.Errorf("resolve --pid path: %w", err)
		}
	}
	if overrides.Backup == "" && !IsRunningInContainer() {
		if !existingDirectoryWritable(dirs.Backup) {
			if isPrivileged() {
				dirs.Backup = filepath.Join(dirs.Data, "backup")
			} else {
				dirs.Backup = filepath.Join(homeDirectory(), ".local", "share", "Backups", OrgName, ProjectName)
			}
		}
	}
	directoryMu.Lock()
	resolved := dirs
	resolvedDirectories = &resolved
	directoryMu.Unlock()
	return dirs, nil
}

func existingDirectoryWritable(directory string) bool {
	info, err := os.Stat(directory)
	if err != nil || !info.IsDir() {
		return false
	}
	if isPrivileged() {
		return info.Mode().Perm()&0222 != 0
	}
	return info.Mode().Perm()&0200 != 0
}

// SafeDirPath rejects control characters and traversal while preserving absolute paths.
func SafeDirPath(input string) (string, error) {
	if input == "" {
		return "", fmt.Errorf("empty path")
	}
	for _, character := range input {
		if unicode.IsControl(character) {
			return "", fmt.Errorf("control characters are not allowed")
		}
	}
	for _, segment := range strings.Split(filepath.ToSlash(input), "/") {
		if segment == ".." {
			return "", fmt.Errorf("path traversal is not allowed")
		}
	}
	return filepath.Clean(input), nil
}

func normalizePath(input string) string {
	if input == "" {
		return ""
	}
	for _, segment := range strings.Split(input, "/") {
		if segment == ".." {
			return ""
		}
	}
	cleaned := strings.Trim(path.Clean(input), "/")
	if strings.Contains(cleaned, "..") {
		return ""
	}
	return cleaned
}

func validatePathSegment(segment string) error {
	if len(segment) > 64 {
		return ErrPathTooLong
	}
	if segment == "." || segment == ".." || strings.Contains(segment, "..") {
		return ErrPathTraversal
	}
	if !validPathSegment.MatchString(segment) {
		return ErrInvalidPath
	}
	return nil
}

func validatePath(value string) error {
	if len(value) > 2048 {
		return ErrPathTooLong
	}
	if strings.Contains(value, "..") {
		return ErrPathTraversal
	}
	for _, segment := range strings.Split(strings.Trim(value, "/"), "/") {
		if segment == "" {
			continue
		}
		if err := validatePathSegment(segment); err != nil {
			return err
		}
	}
	return nil
}

func SafePath(input string) (string, error) {
	if err := validatePath(input); err != nil {
		return "", err
	}
	return normalizePath(input), nil
}

func SafeResourcePath(input string) (string, error) {
	if len(input) > 2048 || strings.Contains(input, "\\") {
		return "", ErrPathTraversal
	}
	var segments []string
	for _, segment := range strings.Split(strings.Trim(input, "/"), "/") {
		if segment == "" {
			continue
		}
		if len(segment) > 255 || !validFileSegment.MatchString(segment) {
			return "", ErrInvalidPath
		}
		segments = append(segments, segment)
	}
	if len(segments) == 0 {
		return "", ErrInvalidPath
	}
	return strings.Join(segments, "/"), nil
}

func SafeFilePath(baseDirectory, userPath string) (string, error) {
	safe, err := SafeResourcePath(userPath)
	if err != nil {
		return "", err
	}
	fullPath, err := filepath.Abs(filepath.Join(baseDirectory, safe))
	if err != nil {
		return "", err
	}
	absBase, err := filepath.Abs(baseDirectory)
	if err != nil {
		return "", err
	}
	if !strings.HasPrefix(fullPath, absBase+string(filepath.Separator)) && fullPath != absBase {
		return "", ErrPathTraversal
	}
	return fullPath, nil
}

func probeWritableDirectory(directory string) bool {
	if err := os.MkdirAll(directory, 0755); err != nil {
		return false
	}
	file, err := os.CreateTemp(directory, ".quotes-write-check-")
	if err != nil {
		return false
	}
	name := file.Name()
	if file.Close() != nil {
		_ = os.Remove(name)
		return false
	}
	return os.Remove(name) == nil
}

func GetDefaultDirs(projectName string) (configDir, dataDir, logsDir string) {
	dirs := directoriesForOS(projectName, runtime.GOOS, isPrivileged(), homeDirectory(), os.Getenv, IsRunningInContainer())
	return dirs.Config, dirs.Data, dirs.Logs
}

func defaultDirsForOS(projectName, goos string, privileged bool, homeDir string, getenv func(string) string) (configDir, dataDir, logsDir string) {
	dirs := directoriesForOS(projectName, goos, privileged, homeDir, getenv, false)
	return dirs.Config, dirs.Data, dirs.Logs
}

func directoriesForOS(projectName, goos string, privileged bool, homeDir string, getenv func(string) string, container bool) Directories {
	if container {
		base := filepath.Join("/data", projectName)
		return Directories{
			Config: "/config/" + projectName, Data: base,
			Cache: filepath.Join(base, "cache"), Logs: filepath.Join("/data/log", projectName),
			Backup: filepath.Join("/data/backups", projectName), PID: filepath.Join(base, projectName+".pid"),
			SSL: filepath.Join("/config", projectName, "ssl"), Security: filepath.Join(base, "security"),
			Database: "/data/db/sqlite",
		}
	}
	base := filepath.Join(OrgName, projectName)
	var configDir, dataDir, cacheDir, logsDir, backupDir, pidDir, sslDir, securityDir, databaseDir string
	if privileged {
		switch goos {
		case "windows":
			root := getenv("ProgramData")
			if root == "" {
				root = `C:\ProgramData`
			}
			rootDir := filepath.Join(root, base)
			configDir = filepath.Join(rootDir, "config")
			dataDir = filepath.Join(rootDir, "data")
			cacheDir = filepath.Join(rootDir, "cache")
			logsDir = filepath.Join(rootDir, "logs")
			backupDir = filepath.Join(root, "Backups", base)
			pidDir = rootDir
			sslDir = filepath.Join(rootDir, "ssl")
			securityDir = filepath.Join(dataDir, "security")
			databaseDir = filepath.Join(dataDir, "db")
		case "darwin":
			configDir = filepath.Join("/Library/Application Support", base)
			dataDir = filepath.Join(configDir, "data")
			cacheDir = filepath.Join("/Library/Caches", base)
			logsDir = filepath.Join("/Library/Logs", base)
			backupDir = filepath.Join("/Library/Backups", base)
			pidDir = filepath.Join("/var/run", base)
			sslDir = filepath.Join(configDir, "ssl")
			securityDir = filepath.Join(dataDir, "security")
			databaseDir = filepath.Join(dataDir, "db")
		case "freebsd", "openbsd", "netbsd":
			configDir = filepath.Join("/usr/local/etc", base)
			dataDir = filepath.Join("/var/db", base)
			cacheDir = filepath.Join("/var/cache", base)
			logsDir = filepath.Join("/var/log", base)
			backupDir = filepath.Join("/var/backups", base)
			pidDir = filepath.Join("/var/run", base)
			sslDir = filepath.Join(configDir, "ssl")
			securityDir = filepath.Join(dataDir, "security")
			databaseDir = filepath.Join(dataDir, "db")
		default:
			configDir = filepath.Join("/etc", base)
			dataDir = filepath.Join("/var/lib", base)
			cacheDir = filepath.Join("/var/cache", base)
			logsDir = filepath.Join("/var/log", base)
			backupDir = filepath.Join("/mnt/Backups", base)
			pidDir = filepath.Join("/var/run", base)
			sslDir = filepath.Join(configDir, "ssl")
			securityDir = filepath.Join(dataDir, "security")
			databaseDir = filepath.Join(dataDir, "db")
		}
	} else {
		switch goos {
		case "windows":
			configRoot := getenv("APPDATA")
			if configRoot == "" {
				configRoot = filepath.Join(homeDir, "AppData", "Roaming")
			}
			dataRoot := getenv("LOCALAPPDATA")
			if dataRoot == "" {
				dataRoot = filepath.Join(homeDir, "AppData", "Local")
			}
			configDir, dataDir = filepath.Join(configRoot, base), filepath.Join(dataRoot, base)
			cacheDir, logsDir = filepath.Join(dataDir, "cache"), filepath.Join(dataDir, "logs")
			backupDir = filepath.Join(dataRoot, "Backups", base)
			pidDir, sslDir = dataDir, filepath.Join(configDir, "ssl")
			securityDir, databaseDir = filepath.Join(dataDir, "security"), filepath.Join(dataDir, "db")
		case "darwin":
			configDir = filepath.Join(homeDir, "Library", "Application Support", base)
			dataDir = configDir
			cacheDir = filepath.Join(homeDir, "Library", "Caches", base)
			logsDir = filepath.Join(homeDir, "Library", "Logs", base)
			backupDir = filepath.Join(homeDir, "Library", "Backups", base)
			pidDir, sslDir = configDir, filepath.Join(configDir, "ssl")
			securityDir, databaseDir = filepath.Join(configDir, "security"), filepath.Join(configDir, "db")
		default:
			configRoot := getenv("XDG_CONFIG_HOME")
			if configRoot == "" {
				configRoot = filepath.Join(homeDir, ".config")
			}
			dataRoot := getenv("XDG_DATA_HOME")
			if dataRoot == "" {
				dataRoot = filepath.Join(homeDir, ".local", "share")
			}
			cacheRoot := getenv("XDG_CACHE_HOME")
			if cacheRoot == "" {
				cacheRoot = filepath.Join(homeDir, ".cache")
			}
			configDir, dataDir = filepath.Join(configRoot, base), filepath.Join(dataRoot, base)
			cacheDir, logsDir = filepath.Join(cacheRoot, base), filepath.Join(homeDir, ".local", "log", base)
			backupDir = filepath.Join(dataRoot, "Backups", base)
			pidDir, sslDir = dataDir, filepath.Join(configDir, "ssl")
			securityDir, databaseDir = filepath.Join(dataDir, "security"), filepath.Join(dataDir, "db")
		}
	}
	return Directories{Config: configDir, Data: dataDir, Cache: cacheDir, Logs: logsDir, Backup: backupDir, PID: filepath.Join(pidDir, projectName+".pid"), SSL: sslDir, Security: securityDir, Database: databaseDir}
}

func isPrivileged() bool {
	if runtime.GOOS == "windows" {
		return os.Getenv("USERDOMAIN") == os.Getenv("COMPUTERNAME") && os.Getenv("USERNAME") == "Administrator"
	}
	return os.Geteuid() == 0
}

func homeDirectory() string {
	if current, err := user.Current(); err == nil && current.HomeDir != "" {
		return current.HomeDir
	}
	if home := os.Getenv("HOME"); home != "" {
		return home
	}
	return os.Getenv("USERPROFILE")
}

func EnsureDirectories(dirs Directories) error {
	mode := os.FileMode(0755)
	if !isPrivileged() {
		mode = 0700
	}
	for _, dir := range []string{dirs.Config, dirs.Data, dirs.Cache, dirs.Logs, dirs.Backup, filepath.Dir(dirs.PID), dirs.SSL, dirs.Security, dirs.Database} {
		if dir == "" {
			continue
		}
		if err := os.MkdirAll(dir, mode); err != nil {
			return err
		}
		directoryMode := mode
		if isPrivileged() && (dir == dirs.Config || dir == dirs.SSL || dir == dirs.Security || dir == dirs.Database) {
			directoryMode = 0700
		}
		if err := os.Chmod(dir, directoryMode); err != nil {
			return err
		}
		if !probeWritableDirectory(dir) {
			return fmt.Errorf("directory %s is not writable", dir)
		}
	}
	if err := os.Chmod(dirs.Config, 0700); err != nil {
		return err
	}
	return nil
}

func EnsureDir(path string) error { return os.MkdirAll(path, 0750) }

func IsRunningInContainer() bool {
	if os.Getenv("INVOCATION_ID") != "" || os.Getenv("RC_SVCNAME") != "" {
		return false
	}
	if _, err := os.Stat("/run/openrc"); err == nil {
		if data, readErr := os.ReadFile("/proc/1/comm"); readErr == nil && strings.TrimSpace(string(data)) == "openrc-init" {
			return false
		}
	}
	for _, marker := range []string{"/.dockerenv", "/run/.containerenv", "/dev/lxc"} {
		if _, err := os.Stat(marker); err == nil {
			return true
		}
	}
	if os.Getenv("KUBERNETES_SERVICE_HOST") != "" || os.Getenv("container") != "" {
		return true
	}
	if data, err := os.ReadFile("/proc/1/cgroup"); err == nil {
		value := strings.ToLower(string(data))
		if strings.Contains(value, "docker") || strings.Contains(value, "kubepods") || strings.Contains(value, "lxc") {
			return true
		}
	}
	if data, err := os.ReadFile("/proc/1/comm"); err == nil {
		switch strings.TrimSpace(string(data)) {
		case "tini", "dumb-init", "s6-svscan", "runsv", "runsvdir", "catatonit":
			return true
		}
	}
	return false
}

func GetBackupDir() string { return GetDirectories().Backup }

// DefaultPort selects the container port or a currently unused unprivileged port.
func DefaultPort() string {
	if IsRunningInContainer() {
		return "80"
	}
	for attempt := 0; attempt < 1000; attempt++ {
		var sample [2]byte
		if _, err := rand.Read(sample[:]); err != nil {
			break
		}
		port := 64000 + (int(sample[0])<<8|int(sample[1]))%1000
		listener, err := net.Listen("tcp", net.JoinHostPort("::", strconv.Itoa(port)))
		if err != nil {
			listener, err = net.Listen("tcp", net.JoinHostPort("0.0.0.0", strconv.Itoa(port)))
		}
		if err == nil {
			_ = listener.Close()
			return strconv.Itoa(port)
		}
	}
	return "64000"
}
