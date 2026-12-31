//go:build linux

package archive

import (
	"os"

	"golang.org/x/sys/unix"
)

const (
	maxPendingWritebackFiles = 32
	maxPendingWritebackBytes = 16 * 1024 * 1024 // 16 MiB
)

type pendingWritebackFile struct {
	f    *os.File
	size int64
}

// WritebackTracker batches async SYNC_FILE_RANGE_WRITE hints across extracted
// files and completes writeback + FADV_DONTNEED + Close in bounded windows.
type WritebackTracker struct {
	pending      []pendingWritebackFile
	pendingBytes int64
}

// NewWritebackTracker returns a WritebackTracker for staged file writes.
func NewWritebackTracker() *WritebackTracker {
	return &WritebackTracker{}
}

// Track initiates async writeback for f and queues it for bounded wait+FADV_DONTNEED+Close.
func (w *WritebackTracker) Track(f *os.File, size int64) error {
	if f == nil {
		return nil
	}
	if size > 0 {
		_ = unix.SyncFileRange(int(f.Fd()), 0, 0, unix.SYNC_FILE_RANGE_WRITE)
	}
	w.pending = append(w.pending, pendingWritebackFile{f: f, size: size})
	w.pendingBytes += size
	if len(w.pending) >= maxPendingWritebackFiles || w.pendingBytes >= maxPendingWritebackBytes {
		return w.Flush()
	}
	return nil
}

// Flush waits for pending file writeback, drops clean pages via FADV_DONTNEED, and closes all FDs.
func (w *WritebackTracker) Flush() error {
	var firstErr error
	for _, pf := range w.pending {
		fd := int(pf.f.Fd())
		if pf.size > 0 {
			_ = unix.SyncFileRange(
				fd,
				0,
				0,
				unix.SYNC_FILE_RANGE_WAIT_BEFORE|unix.SYNC_FILE_RANGE_WRITE|unix.SYNC_FILE_RANGE_WAIT_AFTER,
			)
		}
		_ = unix.Fadvise(fd, 0, 0, unix.FADV_DONTNEED)
		if err := pf.f.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	w.pending = w.pending[:0]
	w.pendingBytes = 0
	return firstErr
}

// DropReadFileCache hints the kernel to drop clean read pages for f from the page cache.
func DropReadFileCache(f *os.File) {
	if f == nil {
		return
	}
	_ = unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)
}
