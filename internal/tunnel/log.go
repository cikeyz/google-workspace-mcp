package tunnel

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const maxLogBytes = 256 * 1024

// FileLogger writes timestamped lines to a size-rotating log file.
type FileLogger struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
}

// NewFileLogger returns a FileLogger writing to path.
func NewFileLogger(path string) *FileLogger {
	return &FileLogger{path: path, maxBytes: maxLogBytes}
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

	if dir := filepath.Dir(l.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}

	limit := l.maxBytes
	if limit <= 0 {
		limit = maxLogBytes
	}
	if info, err := os.Stat(l.path); err == nil && info.Size() > limit {
		l.rotateLocked()
	}

	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

// rotateLocked attempts an atomic rename to .1; if Windows refuses rename because
// another reader holds the file open, it falls back to copy + truncate so the log
// never grows unbounded.
func (l *FileLogger) rotateLocked() {
	backup := l.path + ".1"
	if err := os.Rename(l.path, backup); err == nil {
		return
	}
	_ = os.Remove(backup)
	if err := os.Rename(l.path, backup); err == nil {
		return
	}
	// Fallback: copy current content to .1, and truncate in place only if the backup completed cleanly.
	src, err := os.Open(l.path)
	if err != nil {
		return
	}
	dst, err := os.OpenFile(backup, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		_ = src.Close()
		return
	}
	_, copyErr := io.Copy(dst, src)
	closeErr := dst.Close()
	_ = src.Close()
	if copyErr == nil && closeErr == nil {
		_ = os.Truncate(l.path, 0)
	}
}
