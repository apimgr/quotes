//go:build !windows

package main

import (
	"os/signal"
	"syscall"
)

func ignoreReloadSignal() { signal.Ignore(syscall.SIGHUP) }
