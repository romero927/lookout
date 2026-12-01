//go:build !windows

package limits

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A helper the wrapped script started in the background is killed with it
// on timeout, not left running.
func TestRunWrappedTimeoutKillsHelpers(t *testing.T) {
	skipWithoutSh(t)
	pidFile := filepath.Join(t.TempDir(), "pid")
	_, err := RunWrapped("sleep 30 & echo $! > "+pidFile+"; wait", nil, 300*time.Millisecond)
	if err == nil {
		t.Fatal("want a timeout")
	}
	b, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatal(rerr)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	deadline := time.Now().Add(2 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("helper %d still running after the timeout", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
