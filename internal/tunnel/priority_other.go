//go:build !windows

package tunnel

func raiseProcessPriority(*FileLogger) {}
