//go:build windows

package limits

import "os/exec"

// killGroup leaves the default on Windows: the timeout kills the shell.
func killGroup(*exec.Cmd) {}
