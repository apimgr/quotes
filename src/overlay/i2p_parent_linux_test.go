//go:build linux

package overlay

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestI2PParentDeathHelper(t *testing.T) {
	pidPath := os.Getenv("QUOTES_I2P_CHILD_PID_FILE")
	if pidPath == "" {
		return
	}
	child := exec.Command("sleep", "300")
	setI2PParentDeathSignal(child)
	if err := child.Start(); err != nil {
		t.Fatalf("start simulated i2pd child: %v", err)
	}
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
		_ = child.Process.Kill()
		t.Fatalf("write simulated i2pd PID: %v", err)
	}
	select {}
}

func TestI2PChildExitsWhenServerProcessIsKilled(t *testing.T) {
	pidPath := filepath.Join(t.TempDir(), "i2pd.pid")
	parent := exec.Command(os.Args[0], "-test.run=^TestI2PParentDeathHelper$")
	parent.Env = append(os.Environ(), "QUOTES_I2P_CHILD_PID_FILE="+pidPath)
	if err := parent.Start(); err != nil {
		t.Fatal(err)
	}
	var childPID int
	t.Cleanup(func() {
		if parent.Process != nil {
			_ = parent.Process.Kill()
			_, _ = parent.Process.Wait()
		}
		if childPID > 0 {
			_ = syscall.Kill(childPID, syscall.SIGKILL)
		}
	})
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(pidPath)
		if err == nil {
			childPID, err = strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil && childPID > 0 {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID <= 0 {
		t.Fatal("server helper did not start the simulated i2pd child")
	}
	if err := parent.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL simulated server process: %v", err)
	}
	_, _ = parent.Process.Wait()
	parent.Process = nil
	exitDeadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(exitDeadline) {
		if !processIsAlive(childPID) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("i2pd child %d survived server SIGKILL", childPID)
}

func processIsAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return err != syscall.ESRCH
	}
	stat, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	commandEnd := strings.LastIndex(string(stat), ") ")
	if commandEnd < 0 || commandEnd+2 >= len(stat) {
		return true
	}
	state := stat[commandEnd+2]
	return state != 'Z' && state != 'X'
}
