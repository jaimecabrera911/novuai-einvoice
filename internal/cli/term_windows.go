//go:build windows

package cli

import (
	"os"
	"syscall"
)

// enableVirtualTerminalProcessing is ENABLE_VIRTUAL_TERMINAL_PROCESSING, not
// exported by the syscall package.
const enableVirtualTerminalProcessing = 0x0004

// terminalDecoration reports whether f is a console that accepts ANSI escapes,
// enabling VT processing when the console exists but has it off.
func terminalDecoration(f *os.File) bool {
	handle := syscall.Handle(f.Fd())
	var mode uint32
	if err := syscall.GetConsoleMode(handle, &mode); err != nil {
		return false // redirigido a un archivo o a una tubería
	}
	if mode&enableVirtualTerminalProcessing != 0 {
		return true
	}
	// syscall exposes GetConsoleMode but not SetConsoleMode: resolve it lazily.
	r, _, _ := procSetConsoleMode.Call(uintptr(handle), uintptr(mode|enableVirtualTerminalProcessing))
	return r != 0
}

var procSetConsoleMode = syscall.NewLazyDLL("kernel32.dll").NewProc("SetConsoleMode")
