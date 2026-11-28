//go:build windows

package ui

import (
	"os"
	"syscall"
)

var (
	kernel32               = syscall.NewLazyDLL("kernel32.dll")
	procSetConsoleMode     = kernel32.NewProc("SetConsoleMode")
	procSetConsoleOutputCP = kernel32.NewProc("SetConsoleOutputCP")
)

const (
	enableEchoInput                 = 0x0004
	enableVirtualTerminalProcessing = 0x0004
	codePageUTF8                    = 65001
)

// isTerminal reports whether f is a console. A character device is not
// enough on Windows: NUL is one too, so ask for the console mode.
func isTerminal(f *os.File) bool {
	var mode uint32
	return syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) == nil
}

func setConsoleMode(f *os.File, mode uint32) bool {
	r, _, _ := procSetConsoleMode.Call(f.Fd(), uintptr(mode))
	return r != 0
}

// enableStyledOutput switches a console to UTF-8 and turns on processing of
// color codes. Consoles that predate both (and the default console of older
// Windows Server releases until asked) would otherwise print the raw escape
// sequences. It reports false when color codes cannot be used.
func enableStyledOutput(f *os.File) bool {
	_, _, _ = procSetConsoleOutputCP.Call(codePageUTF8)
	var mode uint32
	if syscall.GetConsoleMode(syscall.Handle(f.Fd()), &mode) != nil {
		return false
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	return setConsoleMode(f, mode|enableVirtualTerminalProcessing)
}

// StdinIsTerminal reports whether a person can type an answer.
func StdinIsTerminal() bool { return isTerminal(os.Stdin) }

// SetStdinEcho turns echo of typed characters on or off and reports whether
// it worked.
func SetStdinEcho(on bool) bool {
	var mode uint32
	if syscall.GetConsoleMode(syscall.Handle(os.Stdin.Fd()), &mode) != nil {
		return false
	}
	if on {
		mode |= enableEchoInput
	} else {
		mode &^= enableEchoInput
	}
	return setConsoleMode(os.Stdin, mode)
}
