//go:build !windows

package main

import (
	"os/exec"
	"syscall"
	"time"
)

// killTree makes a timeout stop the whole process group, not just the parent.
func killTree(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Cancel = func() error { return syscall.Kill(-c.Process.Pid, syscall.SIGKILL) }
	c.WaitDelay = 5 * time.Second
}
