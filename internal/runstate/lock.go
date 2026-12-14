package runstate

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// ErrLocked is returned when another worker already holds the apply lock for an FSID.
var ErrLocked = errors.New("another apply run holds the lock for this cluster")

// Lock is an exclusive flock held for the lifetime of a worker. The lock is tied to
// the open file description, so it survives fork+exec (fd inheritance) and is released
// only when every fd referring to it is closed or the process exits — which is exactly
// how a crashed/OOM-killed worker is detected (the lock becomes acquirable again).
type Lock struct {
	file *os.File
}

// AcquireLock opens the lock file and takes a non-blocking exclusive flock. It returns
// ErrLocked if another process holds it.
func AcquireLock(path string) (*Lock, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, filePerm)
	if err != nil {
		return nil, fmt.Errorf("failed to open lock file %q: %w", path, err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("failed to lock %q: %w", path, err)
	}
	return &Lock{file: file}, nil
}

// NewLockFromFD adopts an already-held lock inherited from a parent process via an
// extra file descriptor. The caller MUST keep the returned *Lock reachable (and call
// Release on exit) so Go's GC finalizer never closes the fd and drops the lock early.
func NewLockFromFD(fd uintptr, name string) *Lock {
	return &Lock{file: os.NewFile(fd, name)}
}

// File exposes the underlying *os.File so it can be handed to a child via ExtraFiles.
func (l *Lock) File() *os.File { return l.file }

// Release unlocks and closes the lock file.
func (l *Lock) Release() error {
	if l.file == nil {
		return nil
	}
	_ = syscall.Flock(int(l.file.Fd()), syscall.LOCK_UN)
	err := l.file.Close()
	l.file = nil
	return err
}

// IsLocked reports whether some process currently holds the apply lock at path. It
// probes with a non-blocking exclusive flock and immediately releases if it succeeds,
// so it never steals the lock from a live worker.
func IsLocked(path string) (bool, error) {
	file, err := os.OpenFile(path, os.O_RDWR, filePerm)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	defer file.Close()

	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}
		return false, err
	}
	// We got it, so nobody held it; release immediately.
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return false, nil
}
