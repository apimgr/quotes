//go:build linux

package main

import (
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"syscall"
)

func prepareLifecycleTestChild(command *exec.Cmd, root, executable string) bool {
	account, err := user.Lookup("nobody")
	if err != nil {
		return false
	}
	uid, err := strconv.ParseUint(account.Uid, 10, 32)
	if err != nil {
		return false
	}
	gid, err := strconv.ParseUint(account.Gid, 10, 32)
	if err != nil {
		return false
	}
	if err := os.Chown(root, int(uid), int(gid)); err != nil {
		return false
	}
	if err := os.Chown(executable, int(uid), int(gid)); err != nil {
		return false
	}
	if err := os.Chown(filepath.Join(root, "coverage"), int(uid), int(gid)); err != nil {
		return false
	}
	command.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), NoSetGroups: true}}
	return true
}
