//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

func daemonizeProcess(args []string) (bool, error) {
	executable, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("resolve executable for daemon: %w", err)
	}
	childArgs := make([]string, 0, len(args))
	for _, argument := range args {
		if argument == "--daemon" {
			continue
		}
		childArgs = append(childArgs, argument)
	}
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open null device: %w", err)
	}
	defer func() { _ = null.Close() }()
	env := os.Environ()
	env = append(env, "_DAEMON_CHILD=1")
	process, err := os.StartProcess(executable, append([]string{filepath.Base(executable)}, childArgs...), &os.ProcAttr{
		Dir: ".", Env: env, Files: []*os.File{null, null, null}, Sys: &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return false, fmt.Errorf("start detached server: %w", err)
	}
	_ = process.Release()
	fmt.Printf("Daemon started with PID %d\n", process.Pid)
	return true, nil
}
