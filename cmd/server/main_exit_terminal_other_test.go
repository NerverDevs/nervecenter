//go:build !unix && !windows

package main

import (
	"os/exec"
	"testing"
)

func detachServerExitTerminal(t *testing.T, _ *exec.Cmd) {
	t.Helper()
	t.Skip("terminal detachment is not supported on this platform")
}
