//go:build !(linux && (amd64 || arm64))

package sandbox

// flushInput is a no-op where the terminal flush ioctl is not wired up.
func flushInput() {}
