package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

const lockPollInterval = 25 * time.Millisecond

// AcquireLock acquires a per-repository advisory file lock outside the
// repository tree. When shared is true, a shared (LOCK_SH) lock is acquired;
// otherwise an exclusive (LOCK_EX) lock is acquired.
func AcquireLock(ctx context.Context, root string, shared bool) (release func() error, err error) {
	if err := ctx.Err(); err != nil {
		return nil, &Error{Op: "lock", Err: err}
	}

	canonicalRoot, err := canonicalizeRoot(root)
	if err != nil {
		return nil, &Error{Op: "lock", Err: err}
	}

	lockDir := resolveLockDir()
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return nil, &Error{Op: "lock", Err: err}
	}

	sum := sha256.Sum256([]byte(canonicalRoot))
	lockPath := filepath.Join(lockDir, hex.EncodeToString(sum[:])[:16]+".lock")

	fd, err := syscall.Open(lockPath, syscall.O_CREAT|syscall.O_RDWR|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, &Error{Op: "lock", Err: err}
	}
	lock := os.NewFile(uintptr(fd), lockPath)

	how := syscall.LOCK_EX
	if shared {
		how = syscall.LOCK_SH
	}

	for {
		err = syscall.Flock(fd, how|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			return nil, &Error{Op: "lock", Err: errors.Join(err, lock.Close())}
		}

		timer := time.NewTimer(lockPollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, &Error{Op: "lock", Err: errors.Join(ctx.Err(), lock.Close())}
		case <-timer.C:
		}
	}

	var (
		once       sync.Once
		releaseErr error
	)
	return func() error {
		once.Do(func() {
			unlockErr := syscall.Flock(fd, syscall.LOCK_UN)
			closeErr := lock.Close()
			if joined := errors.Join(unlockErr, closeErr); joined != nil {
				releaseErr = &Error{Op: "unlock", Err: joined}
			}
		})
		return releaseErr
	}, nil
}

func canonicalizeRoot(root string) (string, error) {
	if root == "" {
		root = "."
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

func resolveLockDir() string {
	if dir := os.Getenv("OMNI_LOCK_DIR"); dir != "" {
		return dir
	}
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "agent-runner", "locks")
	}
	return filepath.Join(os.TempDir(), "agent-runner-locks")
}
