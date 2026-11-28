//go:build !windows

package ui

import (
	"os"
	"os/exec"
)

// isTerminal reports whether f is a character device, which is how a
// terminal appears.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// enableStyledOutput prepares a terminal for color codes. Unix terminals
// need no preparation.
func enableStyledOutput(*os.File) bool { return true }

// StdinIsTerminal reports whether a person can type an answer. Being a
// character device is not enough, because /dev/null is one too, so stty must
// also be able to read the terminal settings.
func StdinIsTerminal() bool {
	if !isTerminal(os.Stdin) {
		return false
	}
	c := exec.Command("stty", "-g")
	c.Stdin = os.Stdin
	return c.Run() == nil
}

// SetStdinEcho turns echo of typed characters on or off and reports whether
// it worked.
func SetStdinEcho(on bool) bool {
	arg := "-echo"
	if on {
		arg = "echo"
	}
	c := exec.Command("stty", arg)
	c.Stdin = os.Stdin
	return c.Run() == nil
}
