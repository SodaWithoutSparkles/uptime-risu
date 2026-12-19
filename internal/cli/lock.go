package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// LockFile is the daemon's liveness artifact inside the data directory. Its
// contents name the owning PID for operator messages, but ownership itself is
// the OS advisory lock held on the file, not the PID. Two processes cannot hold
// the same lock, so a second daemon and `risu db rebuild-intervals` are
// mutually exclusive by construction, and a crashed holder releases its lock
// when the kernel closes the file.
const LockFile = "risud.lock"

// daemonLock is a held advisory lock on LockFile. PID and StartedAt are the
// informational document written while the lock is held; f is the open file
// description the flock belongs to.
type daemonLock struct {
	PID       int    `json:"pid"`
	StartedAt string `json:"started_at"`

	f    *os.File
	path string
	once sync.Once
}

// LockedError reports that another process holds the data directory lock. PID is
// the best-effort reading of the holder's lock document, or 0 when it could not
// be read (for example between the holder's flock and its write).
type LockedError struct {
	PID int
}

// Error implements error. The word "already running" is what operators and the
// CLI tests look for on a second daemon start.
func (e *LockedError) Error() string {
	if e.PID > 0 {
		return fmt.Sprintf("risud is already running (pid %d) for this data directory", e.PID)
	}
	return "risud is already running for this data directory"
}

// daemonLockPath is the lock file inside dataDir.
func daemonLockPath(dataDir string) string {
	return filepath.Join(dataDir, LockFile)
}

// daemonLockAttempts bounds the open/lock/inode-verify retry loop. A retry only
// happens when the path was unlinked or replaced between open and flock, which
// takes another process winning a narrow race; five chances is far past
// anything legitimate.
const daemonLockAttempts = 5

// daemonLockPID reads the PID recorded in the lock document without locking. It
// is best effort: an absent, unreadable or malformed document, or one that is
// mid-write, reports 0. It exists for messages only; ownership is never decided
// from it.
func daemonLockPID(dataDir string) int {
	data, err := os.ReadFile(daemonLockPath(dataDir))
	if err != nil {
		return 0
	}
	var doc daemonLock
	if err := json.Unmarshal(data, &doc); err != nil {
		return 0
	}
	if doc.PID <= 0 {
		return 0
	}
	return doc.PID
}

// acquireDaemonLock claims dataDir for this process with an OS advisory lock.
//
// The file is opened (never with O_EXCL, so a stale file left by a crashed
// process is harmless), flocked non-blocking, and only then truncated and
// written. A holder that crashes leaves the file behind but the kernel drops the
// lock, so the next starter simply acquires it. A holder that is alive makes
// flock fail with EWOULDBLOCK, which is reported as *LockedError.
//
// After locking, the path is re-checked against the locked inode. Without that
// check, a lock taken on an inode an exiting holder had already unlinked would
// protect nothing: the path would name a new file that another process could
// lock. A mismatch means the race was lost, so the descriptor is released and
// the attempt repeated a bounded number of times.
func acquireDaemonLock(dataDir string) (*daemonLock, error) {
	path := daemonLockPath(dataDir)

	for attempt := 0; attempt < daemonLockAttempts; attempt++ {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			return nil, fmt.Errorf("open lock file %s: %w", path, err)
		}

		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
			_ = f.Close()
			if errors.Is(err, syscall.EWOULDBLOCK) {
				return nil, &LockedError{PID: daemonLockPID(dataDir)}
			}
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}

		// The path may have been unlinked or replaced between the open and the
		// flock. Only a descriptor whose inode is still the one at the path
		// protects the directory.
		locked, lockedErr := f.Stat()
		current, currentErr := os.Stat(path)
		if lockedErr == nil && currentErr == nil && os.SameFile(locked, current) {
			lock := &daemonLock{
				PID:       os.Getpid(),
				StartedAt: time.Now().UTC().Format(time.RFC3339),
				f:         f,
				path:      path,
			}
			if err := lock.write(); err != nil {
				_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				_ = f.Close()
				return nil, err
			}
			return lock, nil
		}

		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}

	return nil, fmt.Errorf("lock file %s: it kept being replaced by another process", path)
}

// write truncates and writes the informational document while the lock is held.
// Readers only consult it for a PID; a torn read is handled by daemonLockPID's
// best-effort contract.
func (l *daemonLock) write() error {
	data, err := json.Marshal(l)
	if err != nil {
		return fmt.Errorf("encode lock file %s: %w", l.path, err)
	}
	data = append(data, '\n')
	if err := l.f.Truncate(0); err != nil {
		return fmt.Errorf("truncate lock file %s: %w", l.path, err)
	}
	if _, err := l.f.WriteAt(data, 0); err != nil {
		return fmt.Errorf("write lock file %s: %w", l.path, err)
	}
	return nil
}

// Release removes the lock path while the lock is still held, then unlocks and
// closes it. Removing first means a waiter that opened the old inode will fail
// the inode check and retry against the new path, instead of locking a file no
// longer visible at the path. Release is idempotent.
//
// The unlink is conditional on the path still naming the inode this lock holds.
// Another process may have already replaced the path (a waiter that lost the
// inode race removes nothing, but an operator or a crash-recovery tool can
// recreate it); unlinking blindly would then delete a file this lock never
// owned and could drop a live successor's lock document, so a later starter
// would read no PID while the successor still holds the directory.
func (l *daemonLock) Release() {
	if l == nil {
		return
	}
	l.once.Do(func() {
		if l.f == nil {
			return
		}
		held, errHeld := l.f.Stat()
		current, errPath := os.Stat(l.path)
		if errHeld == nil && errPath == nil && os.SameFile(held, current) {
			_ = os.Remove(l.path) // we still own the inode we are about to unlink
		}
		_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
		_ = l.f.Close()
		l.f = nil
	})
}
