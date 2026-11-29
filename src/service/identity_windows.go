//go:build windows

package service

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/apimgr/quotes/src/paths"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// PrepareRuntimeIdentity relies on the Windows service's Virtual Service Account.
func PrepareRuntimeIdentity(paths ...string) error { return nil }

func EnsureRuntimeAccount(dataDir string) error { return nil }

func RemoveManagedServiceAccount(dataDir string) error { return nil }

func isPrivileged() bool { return IsElevated() }

func IsElevated() bool { return windows.GetCurrentProcessToken().IsElevated() }

func CanEscalate() bool {
	if IsElevated() {
		return true
	}
	var administrators *windows.SID
	if err := windows.AllocateAndInitializeSid(&windows.SECURITY_NT_AUTHORITY, 2, windows.SECURITY_BUILTIN_DOMAIN_RID, windows.DOMAIN_ALIAS_RID_ADMINS, 0, 0, 0, 0, 0, 0, &administrators); err != nil {
		return false
	}
	defer windows.FreeSid(administrators)
	groups, err := windows.GetCurrentProcessToken().GetTokenGroups()
	if err != nil {
		return false
	}
	for _, group := range groups.AllGroups() {
		if windows.EqualSid(group.Sid, administrators) {
			return true
		}
	}
	return false
}

func ExecElevated(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("missing command to run with elevated privileges")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	parameters := make([]string, 0, len(args)-1)
	for _, arg := range args[1:] {
		parameters = append(parameters, quoteWindowsArgument(arg))
	}
	parameterText, err := windows.UTF16PtrFromString(strings.Join(parameters, " "))
	if err != nil {
		return err
	}
	verb, _ := windows.UTF16PtrFromString("runas")
	file, err := windows.UTF16PtrFromString(executable)
	if err != nil {
		return err
	}
	directory, err := os.Getwd()
	if err != nil {
		return err
	}
	directoryText, err := windows.UTF16PtrFromString(directory)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, verb, file, parameterText, directoryText, windows.SW_NORMAL)
}

func quoteWindowsArgument(value string) string {
	if value != "" && !strings.ContainsAny(value, " \t\n\v\"") {
		return value
	}
	var output strings.Builder
	output.WriteByte('"')
	backslashes := 0
	for _, character := range value {
		if character == '\\' {
			backslashes++
			continue
		}
		if character == '"' {
			output.WriteString(strings.Repeat("\\", backslashes*2+1))
			output.WriteRune(character)
			backslashes = 0
			continue
		}
		output.WriteString(strings.Repeat("\\", backslashes))
		backslashes = 0
		output.WriteRune(character)
	}
	output.WriteString(strings.Repeat("\\", backslashes*2))
	output.WriteByte('"')
	return output.String()
}

func removeServiceAccount() error {
	return fmt.Errorf("Windows manages the service Virtual Service Account")
}

type windowsServiceHandler struct{ start func(<-chan struct{}) error }

func (handler *windowsServiceHandler) Execute(_ []string, requests <-chan svc.ChangeRequest, statuses chan<- svc.Status) (bool, uint32) {
	stop := make(chan struct{})
	result := make(chan error, 1)
	statuses <- svc.Status{State: svc.StartPending}
	go func() { result <- handler.start(stop) }()
	statuses <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown}
	for {
		select {
		case request := <-requests:
			if request.Cmd == svc.Interrogate {
				statuses <- request.CurrentStatus
				continue
			}
			if request.Cmd == svc.Stop || request.Cmd == svc.Shutdown {
				statuses <- svc.Status{State: svc.StopPending}
				close(stop)
				err := <-result
				if err != nil {
					return true, 1
				}
				statuses <- svc.Status{State: svc.Stopped}
				return false, 0
			}
		case err := <-result:
			if err != nil {
				return true, 1
			}
			return false, 0
		}
	}
}

// RunWindowsService uses SCM when the process was started as a service.
func RunWindowsService(start func(<-chan struct{}) error) error {
	serviceProcess, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if !serviceProcess {
		return start(nil)
	}
	return svc.Run(appName, &windowsServiceHandler{start: start})
}

func createWindowsService() error {
	manager, err := mgr.Connect()
	if err != nil {
		return fmt.Errorf("connect to Windows Service Control Manager: %w", err)
	}
	defer manager.Disconnect()
	name := strings.ToUpper(appName[:1]) + appName[1:] + " API"
	service, err := manager.CreateService(appName, `"`+GetBinaryPath()+`"`, mgr.Config{
		DisplayName:      name,
		Description:      "Quotes read-only API service",
		ServiceStartName: `NT SERVICE\` + appName,
		StartType:        mgr.StartAutomatic,
		ServiceType:      windows.SERVICE_WIN32_OWN_PROCESS,
		SidType:          windows.SERVICE_SID_TYPE_UNRESTRICTED,
	})
	if err != nil {
		return fmt.Errorf("create Windows virtual-service-account service: %w", err)
	}
	_ = service.Close()
	dirs := paths.GetDirectories()
	for _, directory := range []string{dirs.Config, dirs.Data, dirs.Cache, dirs.Logs, dirs.Backup, filepath.Dir(dirs.PID), dirs.SSL, dirs.Security, dirs.Database} {
		if err := os.MkdirAll(directory, 0750); err != nil {
			return fmt.Errorf("create service directory %s: %w", directory, err)
		}
		if err := exec.Command("icacls.exe", directory, "/grant", `NT SERVICE\`+appName+`:(OI)(CI)F`).Run(); err != nil {
			return fmt.Errorf("grant service account access to %s: %w", directory, err)
		}
	}
	return nil
}
