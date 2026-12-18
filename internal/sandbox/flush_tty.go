//go:build linux && (amd64 || arm64)

package sandbox

import (
	"os"
	"syscall"
)

// flushInput discards keys typed but not yet read from the terminal.
func flushInput() {
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY, 0)
	if err != nil {
		return
	}
	defer tty.Close()
	const tcflsh, tciflush = 0x540B, 0 // TCFLSH, TCIFLUSH on linux/amd64 and linux/arm64
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, tty.Fd(), tcflsh, tciflush)
}
