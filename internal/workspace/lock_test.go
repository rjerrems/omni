package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestAcquireLock_SharedConcurrent(t *testing.T) {
	lockDir := t.TempDir()
	t.Setenv("OMNI_LOCK_DIR", lockDir)
	repoRoot := t.TempDir()

	const workers = 5
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	var (
		wg       sync.WaitGroup
		acquired = make(chan struct{}, workers)
		proceed  = make(chan struct{})
		errs     = make(chan error, workers)
	)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := AcquireLock(ctx, repoRoot, true)
			if err != nil {
				errs <- err
				return
			}
			acquired <- struct{}{}
			<-proceed
			if err := release(); err != nil {
				errs <- err
			}
		}()
	}

	for i := 0; i < workers; i++ {
		select {
		case <-acquired:
		case err := <-errs:
			t.Fatalf("unexpected error acquiring shared lock: %v", err)
		case <-ctx.Done():
			t.Fatalf("timed out waiting for concurrent shared locks")
		}
	}

	close(proceed)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected error releasing shared lock: %v", err)
	}
}

func TestAcquireLock_ExclusiveBlocksSharedAndExclusive(t *testing.T) {
	cases := []struct {
		name       string
		waitShared bool
	}{
		{name: "exclusive_blocks_exclusive", waitShared: false},
		{name: "exclusive_blocks_shared", waitShared: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OMNI_LOCK_DIR", t.TempDir())
			repoRoot := t.TempDir()

			releaseFirst, err := AcquireLock(context.Background(), repoRoot, false)
			if err != nil {
				t.Fatalf("AcquireLock(exclusive) failed: %v", err)
			}

			acquired := make(chan error, 1)
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				releaseSecond, err := AcquireLock(ctx, repoRoot, tc.waitShared)
				if err != nil {
					acquired <- err
					return
				}
				acquired <- releaseSecond()
			}()

			select {
			case err := <-acquired:
				t.Fatalf("second caller acquired lock while exclusive lock held (err=%v)", err)
			case <-time.After(80 * time.Millisecond):
			}

			if err := releaseFirst(); err != nil {
				t.Fatalf("releaseFirst failed: %v", err)
			}

			select {
			case err := <-acquired:
				if err != nil {
					t.Fatalf("second caller failed after release: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("second caller did not acquire lock after release")
			}
		})
	}
}

func TestAcquireLock_ContextCancellation(t *testing.T) {
	cases := []struct {
		name       string
		iterations int
		makeCtx    func() (context.Context, context.CancelFunc)
		wantErrIs  error
	}{
		{
			name:       "already_canceled",
			iterations: 1,
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return ctx, cancel
			},
			wantErrIs: context.Canceled,
		},
		{
			name:       "deadline_exceeded_while_waiting",
			iterations: 5,
			makeCtx: func() (context.Context, context.CancelFunc) {
				return context.WithTimeout(context.Background(), 40*time.Millisecond)
			},
			wantErrIs: context.DeadlineExceeded,
		},
		{
			name:       "canceled_while_waiting",
			iterations: 5,
			makeCtx: func() (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(context.Background())
				time.AfterFunc(40*time.Millisecond, cancel)
				return ctx, cancel
			},
			wantErrIs: context.Canceled,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lockDir := t.TempDir()
			t.Setenv("OMNI_LOCK_DIR", lockDir)
			repoRoot := t.TempDir()

			release, err := AcquireLock(context.Background(), repoRoot, false)
			if err != nil {
				t.Fatalf("AcquireLock(exclusive) failed: %v", err)
			}
			defer func() {
				if err := release(); err != nil {
					t.Fatalf("release failed: %v", err)
				}
			}()

			lockEntries, err := os.ReadDir(lockDir)
			if err != nil || len(lockEntries) != 1 {
				t.Fatalf("expected 1 lock file in %s, got %v (err=%v)", lockDir, lockEntries, err)
			}
			lockPath := filepath.Join(lockDir, lockEntries[0].Name())

			baselineFDs, checkFDs := countOpenFDsForPath(t, lockPath)
			if checkFDs && baselineFDs != 1 {
				t.Fatalf("baseline open FDs for %s = %d, want 1", lockPath, baselineFDs)
			}

			for i := 0; i < tc.iterations; i++ {
				ctx, cancel := tc.makeCtx()
				_, err = AcquireLock(ctx, repoRoot, false)
				cancel()
				if !errors.Is(err, tc.wantErrIs) {
					t.Fatalf("iteration %d: AcquireLock() error = %v, want errors.Is(_, %v)", i+1, err, tc.wantErrIs)
				}
				if checkFDs {
					gotFDs, _ := countOpenFDsForPath(t, lockPath)
					if gotFDs != baselineFDs {
						t.Fatalf("iteration %d: open FDs for %s = %d, want baseline %d (leaked descriptor)", i+1, lockPath, gotFDs, baselineFDs)
					}
				}
			}
		})
	}
}

func countOpenFDsForPath(t *testing.T, target string) (int, bool) {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	canonicalTarget := target
	if resolved, err := filepath.EvalSymlinks(target); err == nil {
		canonicalTarget = resolved
	}
	count := 0
	for _, entry := range entries {
		link, err := os.Readlink(filepath.Join("/proc/self/fd", entry.Name()))
		if err != nil {
			continue
		}
		if link == target || link == canonicalTarget {
			count++
		}
	}
	return count, true
}

func TestAcquireLock_IdempotentReleaseAndLocation(t *testing.T) {
	lockDir := t.TempDir()
	t.Setenv("OMNI_LOCK_DIR", lockDir)
	repoRoot := t.TempDir()

	release, err := AcquireLock(context.Background(), repoRoot, false)
	if err != nil {
		t.Fatalf("AcquireLock failed: %v", err)
	}

	for i := 0; i < 3; i++ {
		if err := release(); err != nil {
			t.Fatalf("release call %d failed: %v", i+1, err)
		}
	}

	repoEntries, err := os.ReadDir(repoRoot)
	if err != nil {
		t.Fatalf("ReadDir(repoRoot) failed: %v", err)
	}
	if len(repoEntries) != 0 {
		t.Fatalf("expected no lock files in repoRoot, found %d entries", len(repoEntries))
	}

	lockEntries, err := os.ReadDir(lockDir)
	if err != nil {
		t.Fatalf("ReadDir(lockDir) failed: %v", err)
	}
	if len(lockEntries) != 1 || filepath.Ext(lockEntries[0].Name()) != ".lock" {
		t.Fatalf("expected 1 .lock file in lockDir, got %v", lockEntries)
	}
}
