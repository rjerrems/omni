package quota_test

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/router"
)

func TestInterleavedAdapterErrorPreservesRateLimitForIgnoreAdapterCooldownRouting(t *testing.T) {
	now := time.Date(2026, 10, 24, 13, 0, 0, 0, time.UTC)
	cfg := provider.DefaultModelConfig()
	cfg.DisabledProviders = []string{"agy", "codex"}
	claudeModel := cfg.ProviderModels["claude"].DefaultModel

	path := filepath.Join(t.TempDir(), "quota.json")
	enteredTx := make(chan struct{})
	resumeTx := make(chan struct{})
	adapterStore := &quota.Store{Path: path}
	quota.SetBeforeTransaction(adapterStore, func() {
		close(enteredTx)
		<-resumeTx
	})
	rateLimitStore := &quota.Store{Path: path}

	var wg sync.WaitGroup
	var recErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		recErr = adapterStore.Record(context.Background(), "claude", claudeModel, quota.AdapterError, "unexpected argument", now.Add(time.Second))
	}()

	<-enteredTx
	if err := rateLimitStore.Record(context.Background(), "claude", claudeModel, quota.RateLimited, "Retry-After: 120", now); err != nil {
		close(resumeTx)
		wg.Wait()
		t.Fatal(err)
	}
	close(resumeTx)
	wg.Wait()
	if recErr != nil {
		t.Fatal(recErr)
	}

	state, err := rateLimitStore.Snapshot(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Candidates(router.Task{}, router.Options{
		Config:                &cfg,
		IgnoreAdapterCooldown: true,
	}, state, now.Add(2*time.Second)); err == nil {
		t.Fatalf("expected routing with IgnoreAdapterCooldown to remain blocked by preserved RateLimited circuit, got nil error")
	}
}
