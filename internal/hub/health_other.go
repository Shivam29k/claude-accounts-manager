//go:build !linux

package hub

// Running processes are only inspected on Linux (/proc).
func processWarnings(ignore func(pid int) bool) []string { return nil }
