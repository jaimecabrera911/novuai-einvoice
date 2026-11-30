//go:build !windows

package cli

import "os"

// terminalDecoration reports whether f is a character device (a TTY).
func terminalDecoration(f *os.File) bool {
	fi, err := f.Stat()
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeCharDevice != 0
}
