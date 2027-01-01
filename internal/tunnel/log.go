package tunnel

import (
	"fmt"
	"os"
	"sync"
	"time"
)

const maxLogBytes = 256 * 1024

// FileLogger writes timestamped lines to a size-rotating log file.
type FileLogger struct {
	mu   sync.Mutex
	path string
}

// NewFileLogger returns a FileLogger writing to path.
func NewFileLogger(path string) *FileLogger {
	return &FileLogger{path: path}
}

// Printf writes one formatted line to the log file; I/O errors are ignored so
// a locked log file never disrupts live tunnels.
func (l *FileLogger) Printf(format string, args ...any) {
	if l == nil || l.path == "" {
		return
	}
	msg := fmt.Sprintf(format, args...)
	line := fmt.Sprintf("%s %s\n", time.Now().Format("2006-01-02 15:04:05"), msg)

	l.mu.Lock()
	defer l.mu.Unlock()

	if info, err := os.Stat(l.path); err == nil && info.Size() > maxLogBytes {
		_ = os.Remove(l.path + ".1")
		_ = os.Rename(l.path, l.path+".1")
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}
