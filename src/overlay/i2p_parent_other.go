//go:build !linux

package overlay

import "os/exec"

func setI2PParentDeathSignal(command *exec.Cmd) {}
