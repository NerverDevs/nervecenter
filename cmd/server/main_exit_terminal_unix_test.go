//go:build unix

package main

import (
	"os/exec"
	"syscall"
	"testing"
)

func detachServerExitTerminal(t *testing.T, command *exec.Cmd) {
	t.Helper()
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
