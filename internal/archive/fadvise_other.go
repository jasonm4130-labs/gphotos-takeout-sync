//go:build !linux

package archive

import "os"

// WritebackTracker closes tracked files on non-Linux platforms.
type WritebackTracker struct{}

// NewWritebackTracker returns a WritebackTracker.
func NewWritebackTracker() *WritebackTracker {
	return &WritebackTracker{}
}

// Track closes f on non-Linux platforms.
func (w *WritebackTracker) Track(f *os.File, _ int64) error {
	if f == nil {
		return nil
	}
	return f.Close()
}

// Flush is a no-op on non-Linux platforms.
func (w *WritebackTracker) Flush() error {
	return nil
}

// DropReadFileCache is a no-op on non-Linux platforms.
func DropReadFileCache(_ *os.File) {}
