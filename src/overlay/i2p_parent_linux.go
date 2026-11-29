//go:build linux

package overlay

import (
	"os/exec"
	"syscall"
)

func setI2PParentDeathSignal(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGTERM}
}
