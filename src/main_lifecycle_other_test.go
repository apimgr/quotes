//go:build !linux

package main

import "os/exec"

func prepareLifecycleTestChild(_ *exec.Cmd, _, _ string) bool { return false }
