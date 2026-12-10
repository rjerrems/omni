package experiment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/rjerrems/omni/internal/paths"
)

// ActiveExperiment is the currently running experiment.
type ActiveExperiment struct {
	ID           string    `json:"id"`
	Version      int       `json:"version"`
	Subcommands  []string  `json:"subcommands,omitempty"`
	Salt         string    `json:"salt,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	ExpiresAt    time.Time `json:"expires_at,omitempty"`
	TargetPerArm int       `json:"target_per_arm,omitempty"`
	ConfigHash   string    `json:"config_hash,omitempty"`
	Owner        string    `json:"owner,omitempty"`
}

// IsExpired reports whether the experiment has expired at now.
func (a *ActiveExperiment) IsExpired(now time.Time) bool {
	return a != nil && !a.ExpiresAt.IsZero() && !now.Before(a.ExpiresAt)
}

// Config is the durable experiments.json content.
type Config struct {
	Active *ActiveExperiment `json:"active,omitempty"`
}

// DefaultPath returns the config path and whether it came from the environment.
func DefaultPath(quotaPath string) (string, bool) {
	if env := paths.FirstEnv("OMNI_EXPERIMENTS_FILE", "AGENT_RUNNER_EXPERIMENTS_FILE"); env != "" {
		return env, true
	}
	return filepath.Join(filepath.Dir(quotaPath), "experiments.json"), false
}

// DefaultStoreDir returns the per-experiment store directory.
func DefaultStoreDir(configPath string) string {
	return filepath.Join(filepath.Dir(configPath), "experiments")
}

func normalizeActive(a *ActiveExperiment) error {
	spec, ok := Lookup(a.ID)
	if !ok {
		return fmt.Errorf("unknown experiment id %q", a.ID)
	}
	if a.Version <= 0 {
		a.Version = spec.Version
	}
	if len(a.Subcommands) == 0 {
		a.Subcommands = spec.Subcommands
	}
	return nil
}

// LoadConfig reads and validates the config; a missing file yields an empty Config.
func LoadConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read experiments config: %w", err)
	}
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return Config{}, fmt.Errorf("parse experiments config: %w", err)
	}
	if cfg.Active != nil {
		if err := normalizeActive(cfg.Active); err != nil {
			return Config{}, fmt.Errorf("validate experiments config: %w", err)
		}
	}
	return cfg, nil
}

// SaveConfig atomically writes cfg to path under a file lock.
func SaveConfig(ctx context.Context, path string, cfg Config) error {
	if cfg.Active != nil {
		a := *cfg.Active
		if err := normalizeActive(&a); err != nil {
			return fmt.Errorf("validate experiments config: %w", err)
		}
		cfg.Active = &a
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal experiments config: %w", err)
	}
	data = append(data, '\n')
	return withFileLock(ctx, path+".lock", func() error {
		return writeFileAtomic(path, data)
	})
}

func withFileLock(ctx context.Context, lockPath string, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(lockPath), 0o700); err != nil {
		return fmt.Errorf("create lock dir: %w", err)
	}
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock file: %w", err)
	}
	defer f.Close()
	for {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("acquire lock: %w", err)
		}
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			return fmt.Errorf("acquire lock: %w", err)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("acquire lock: %w", ctx.Err())
		case <-time.After(2 * time.Millisecond):
		}
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("acquire lock: %w", err)
	}
	return fn()
}

func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	name := tmp.Name()
	fail := func(msg string, err error) error {
		_ = tmp.Close()
		_ = os.Remove(name)
		return fmt.Errorf("%s: %w", msg, err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		return fail("chmod temp file", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fail("write temp file", err)
	}
	if err := tmp.Sync(); err != nil {
		return fail("sync temp file", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("rename temp file: %w", err)
	}
	return nil
}
