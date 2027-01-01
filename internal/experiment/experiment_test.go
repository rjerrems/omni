package experiment

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestLookupAndSubcommand(t *testing.T) {
	wantVersions := map[string]int{
		IDBuilderEffortAB: 1,
		IDPairRoutingAB:   1,
		IDCriticEffortAB:  2,
	}
	for _, id := range []string{IDBuilderEffortAB, IDPairRoutingAB, IDCriticEffortAB} {
		s, ok := Lookup("  " + strings.ToUpper(id) + " ")
		if !ok || s.ID != id || s.Version != wantVersions[id] || len(s.Arms) != 2 {
			t.Fatalf("lookup %s: %+v %v", id, s, ok)
		}
		if !s.AllowsSubcommand(" REFINE ") || s.AllowsSubcommand("run") {
			t.Fatalf("subcommand check failed for %s", id)
		}
		s.Arms[0] = "x"
		s2, _ := Lookup(id)
		if s2.Arms[0] == "x" {
			t.Fatal("registry mutated")
		}
		if !IsRegistered(id) {
			t.Fatal("not registered")
		}
	}
	if IsRegistered("nope") {
		t.Fatal("unexpected")
	}
	l := List()
	if len(l) != 3 || l[0].ID > l[1].ID || l[1].ID > l[2].ID {
		t.Fatalf("list: %+v", l)
	}
}

func TestIsOff(t *testing.T) {
	for v, want := range map[string]bool{"off": true, " NONE ": true, "Disabled": true, "on": false, "": false} {
		if IsOff(v) != want {
			t.Errorf("IsOff(%q)", v)
		}
	}
}

func TestTaskUnitKey(t *testing.T) {
	if len(TaskUnitKey("w", "p")) != 16 {
		t.Fatal("len")
	}
	if TaskUnitKey("w", "  p ") != TaskUnitKey("w", "p") {
		t.Fatal("trim")
	}
	// 511 ASCII bytes + a 2-byte rune straddling the 512 boundary.
	base := strings.Repeat("a", 511)
	a := TaskUnitKey("w", base+"é"+"tail1")
	b := TaskUnitKey("w", base+"é"+"tail2")
	if a != b {
		t.Fatal("truncation should ignore tail")
	}
	if a != TaskUnitKey("w", base) {
		t.Fatal("rune must be dropped whole at boundary")
	}
	if TaskUnitKey("w1", "p") == TaskUnitKey("w2", "p") {
		t.Fatal("workspace must matter")
	}
}

func TestAssignArm(t *testing.T) {
	spec, _ := Lookup(IDBuilderEffortAB)
	if arm, p := AssignArm(Spec{}, "", "k"); arm != "" || p != 0 {
		t.Fatal("empty")
	}
	counts := map[string]int{}
	for i := 0; i < 1000; i++ {
		k := TaskUnitKey("ws", fmt.Sprintf("task %d", i))
		a1, p := AssignArm(spec, "salt", k)
		a2, _ := AssignArm(spec, "salt", k)
		if a1 != a2 || p != 0.5 {
			t.Fatal("nondeterministic")
		}
		counts[a1]++
	}
	for a, c := range counts {
		if c < 440 || c > 560 {
			t.Fatalf("arm %s unbalanced: %d", a, c)
		}
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "experiments.json")
	if c, err := LoadConfig(p); err != nil || c.Active != nil {
		t.Fatal(c, err)
	}
	_ = os.WriteFile(p, []byte("{bad"), 0o600)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("want error")
	}
	_ = os.WriteFile(p, []byte(`{"active":{"id":"nope"}}`), 0o600)
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("want unknown error")
	}
	_ = os.WriteFile(p, []byte(`{"active":{"id":"pair-routing-ab"}}`), 0o600)
	c, err := LoadConfig(p)
	if err != nil || c.Active.Version != 1 || len(c.Active.Subcommands) != 1 {
		t.Fatal(c, err)
	}
	exp := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	in := Config{Active: &ActiveExperiment{ID: IDCriticEffortAB, StartedAt: exp, ExpiresAt: exp, TargetPerArm: 5}}
	if err := SaveConfig(context.Background(), p, in); err != nil {
		t.Fatal(err)
	}
	out, err := LoadConfig(p)
	if err != nil || out.Active.ID != IDCriticEffortAB || out.Active.TargetPerArm != 5 || !out.Active.ExpiresAt.Equal(exp) {
		t.Fatal(out, err)
	}
	if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o600 {
		t.Fatal("perm")
	}
	if err := SaveConfig(context.Background(), p, Config{Active: &ActiveExperiment{ID: "x"}}); err == nil {
		t.Fatal("want error")
	}
	if !out.Active.IsExpired(exp) || out.Active.IsExpired(exp.Add(-time.Second)) {
		t.Fatal("expiry")
	}
	var nilA *ActiveExperiment
	if nilA.IsExpired(exp) {
		t.Fatal("nil")
	}
	t.Setenv("OMNI_EXPERIMENTS_FILE", "")
	t.Setenv("AGENT_RUNNER_EXPERIMENTS_FILE", "")
	if got, env := DefaultPath("/a/b/quota.json"); got != "/a/b/experiments.json" || env {
		t.Fatal(got)
	}
	t.Setenv("AGENT_RUNNER_EXPERIMENTS_FILE", " /z/e.json ")
	if got, env := DefaultPath("/a/b/q"); got != "/z/e.json" || !env {
		t.Fatal(got)
	}
	t.Setenv("OMNI_EXPERIMENTS_FILE", " /omni/e.json ")
	if got, env := DefaultPath("/a/b/q"); got != "/omni/e.json" || !env {
		t.Fatal(got)
	}
	if DefaultStoreDir("/a/e.json") != "/a/experiments" {
		t.Fatal("store dir")
	}
}

func TestTryEnroll(t *testing.T) {
	ctx := context.Background()
	st := Store{Dir: t.TempDir()}
	now := time.Now()
	act := ActiveExperiment{ID: IDPairRoutingAB, Version: 1, TargetPerArm: 1}
	ok, arm, retry, skip, note, err := st.TryEnroll(ctx, act, "k1", "pair:default", now)
	if err != nil || !ok || arm != "pair:default" || retry || skip != "" || note != "" {
		t.Fatal(ok, arm, retry, skip, note, err)
	}
	ok, arm, retry, _, _, _ = st.TryEnroll(ctx, act, "k1", "pair:codex_builder", now)
	if !ok || arm != "pair:default" || !retry {
		t.Fatal("retry", ok, arm, retry)
	}
	s, _ := st.ReadState(act.ID, 1)
	if s.UniqueTasksByArm["pair:default"] != 1 || s.EnrolledByArm["pair:default"] != 2 {
		t.Fatalf("%+v", s)
	}
	ok, _, _, skip, _, _ = st.TryEnroll(ctx, act, "k2", "pair:default", now)
	if ok || skip != "arm_capped" {
		t.Fatal("capped", skip)
	}
	if s, _ = st.ReadState(act.ID, 1); s.IneligibleByReason["arm_capped"] != 1 {
		t.Fatal("capped count")
	}
	ok, _, _, _, _, _ = st.TryEnroll(ctx, act, "k3", "pair:codex_builder", now)
	if !ok {
		t.Fatal("other arm")
	}
	ok, _, _, skip, note, _ = st.TryEnroll(ctx, act, "k4", "pair:default", now)
	if ok || skip != "target_reached" || note == "" {
		t.Fatal("target", skip, note)
	}
	_, _, _, skip, note, _ = st.TryEnroll(ctx, act, "k5", "pair:default", now)
	if skip != "target_reached" || note != "" {
		t.Fatal("notice once", skip, note)
	}

	st2 := Store{Dir: t.TempDir()}
	exp := ActiveExperiment{ID: IDPairRoutingAB, Version: 1, ExpiresAt: now.Add(-time.Minute)}
	ok, _, _, skip, note, _ = st2.TryEnroll(ctx, exp, "a", "pair:default", now)
	if ok || skip != "expired" || note == "" {
		t.Fatal("expired", skip, note)
	}
	_, _, _, skip, note, _ = st2.TryEnroll(ctx, exp, "b", "pair:default", now)
	if skip != "expired" || note != "" {
		t.Fatal("expired once")
	}
	if _, _, _, _, _, err := st2.TryEnroll(ctx, ActiveExperiment{ID: "a/b", Version: 1}, "", "x", now); err == nil {
		t.Fatal("bad id")
	}
}

func TestTryEnrollRetryExpiry(t *testing.T) {
	const control, treatment = "pair:default", "pair:codex_builder"
	ctx := context.Background()
	expires := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		at           time.Time
		bothArmsFull bool
		wantSkip     string
	}{
		{"unexpired at arm cap", expires.Add(-time.Nanosecond), false, ""},
		{"unexpired at target", expires.Add(-time.Nanosecond), true, ""},
		{"at expiry", expires, false, "expired"},
		{"past expiry at target", expires.Add(time.Hour), true, "expired"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := Store{Dir: t.TempDir()}
			active := ActiveExperiment{ID: IDPairRoutingAB, Version: 1, TargetPerArm: 1, ExpiresAt: expires}
			assign := func(key, arm string) {
				t.Helper()
				if ok, got, retry, skip, _, err := st.TryEnroll(ctx, active, key, arm, expires.Add(-time.Hour)); err != nil || !ok || got != arm || retry || skip != "" {
					t.Fatalf("initial enrollment = %v, %q, %v, %q, %v", ok, got, retry, skip, err)
				}
			}
			assign("seen", control)
			if tc.bothArmsFull {
				assign("other", treatment)
			}
			wantEnrolled := 1
			for attempt := 0; attempt < 2; attempt++ {
				ok, arm, retry, skip, note, err := st.TryEnroll(ctx, active, "seen", treatment, tc.at)
				if err != nil || skip != tc.wantSkip {
					t.Fatalf("retry skip = %q, err = %v, want %q", skip, err, tc.wantSkip)
				}
				if tc.wantSkip == "" {
					if !ok || !retry || arm != control || note != "" {
						t.Fatalf("sticky retry = %v, %q, %v, %q", ok, arm, retry, note)
					}
					wantEnrolled++
				} else if ok || retry || arm != "" || (note != "") != (attempt == 0) {
					t.Fatalf("expired retry = %v, %q, %v, %q", ok, arm, retry, note)
				}
			}
			state, err := st.ReadState(active.ID, active.Version)
			if err != nil {
				t.Fatal(err)
			}
			if state.UniqueTasksByArm[control] != 1 || state.EnrolledByArm[control] != wantEnrolled || state.SeenTaskKeys["seen"] != control {
				t.Errorf("enrollment state = %+v, want %d control enrollments for one task", state, wantEnrolled)
			}
			if state.CompletedReason != tc.wantSkip || state.NotifiedComplete != (tc.wantSkip != "") {
				t.Errorf("completion state = %q, notified=%v", state.CompletedReason, state.NotifiedComplete)
			}
		})
	}
}

func TestConcurrentStress(t *testing.T) {
	ctx := context.Background()
	st := Store{Dir: t.TempDir()}
	act := ActiveExperiment{ID: IDBuilderEffortAB, Version: 1}
	spec, _ := Lookup(act.ID)
	const workers, per = 16, 10
	var wg sync.WaitGroup
	errs := make(chan error, workers*per*3)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < per; i++ {
				key := fmt.Sprintf("w%d-i%d", w, i)
				arm, _ := AssignArm(spec, "", key)
				if _, _, _, _, _, err := st.TryEnroll(ctx, act, key, arm, time.Now()); err != nil {
					errs <- err
				}
				if err := st.RecordIneligible(ctx, act, "other"); err != nil {
					errs <- err
				}
				rec := OutcomeRecord{ExperimentID: act.ID, Version: 1, WorkflowID: key, Arm: arm, Subcommand: "refine"}
				if err := st.AppendOutcome(ctx, rec); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	want := map[string]int{}
	for w := 0; w < workers; w++ {
		for i := 0; i < per; i++ {
			a, _ := AssignArm(spec, "", fmt.Sprintf("w%d-i%d", w, i))
			want[a]++
		}
	}
	s, err := st.ReadState(act.ID, 1)
	if err != nil {
		t.Fatal(err)
	}
	for a, n := range want {
		if s.UniqueTasksByArm[a] != n || s.EnrolledByArm[a] != n {
			t.Fatalf("arm %s: %+v want %d", a, s, n)
		}
	}
	if s.IneligibleByReason["other"] != workers*per {
		t.Fatal("ineligible", s.IneligibleByReason)
	}
	recs, err := st.ReadOutcomes(act.ID, 1)
	if err != nil || len(recs) != workers*per {
		t.Fatal(len(recs), err)
	}
	seen := map[string]int{}
	for _, r := range recs {
		seen[r.WorkflowID]++
		wantArm, _ := AssignArm(spec, "", r.WorkflowID)
		if r.ExperimentID != act.ID || r.Version != 1 || r.Arm != wantArm || r.Subcommand != "refine" {
			t.Fatalf("bad record %+v", r)
		}
	}
	for w := 0; w < workers; w++ {
		for i := 0; i < per; i++ {
			if k := fmt.Sprintf("w%d-i%d", w, i); seen[k] != 1 {
				t.Fatalf("workflow %s seen %d times", k, seen[k])
			}
		}
	}
	ls, err := st.ListLedgers()
	if err != nil || len(ls) != 1 {
		t.Fatal(ls, err)
	}
	if l, err := (Store{Dir: filepath.Join(t.TempDir(), "none")}).ListLedgers(); l != nil || err != nil {
		t.Fatal("missing dir")
	}
}

func TestLockCancelNoMutation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "experiments.json")
	held := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withFileLock(context.Background(), path+".lock", func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := SaveConfig(ctx, path, Config{})
	close(release)
	if e := <-done; e != nil {
		t.Fatal(e)
	}
	if err == nil {
		t.Fatal("expected cancellation error")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatal("config written despite cancellation")
	}
}
