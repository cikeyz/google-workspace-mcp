//go:build windows

package tunnel

import (
	"os"

	"golang.org/x/sys/windows"
)

func raiseProcessPriority(log *FileLogger) {
	if os.Getenv("TUNNEL_NO_RAISE_PRIORITY") == "1" {
		return
	}
	if err := windows.SetPriorityClass(windows.CurrentProcess(), windows.HIGH_PRIORITY_CLASS); err != nil {
		log.Printf("priority not raised: %v", err)
	}
}
