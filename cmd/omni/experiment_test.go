package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/experiment"
	"github.com/rjerrems/omni/internal/provider"
	"github.com/rjerrems/omni/internal/quota"
	"github.com/rjerrems/omni/internal/runner"
	"github.com/rjerrems/omni/internal/telemetry"
)

type expEnv struct {
	dir, quota, models, exps string
}

func newExpEnv(t *testing.T) expEnv {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("AGENT_RUNNER_MODELS_FILE", "")
	t.Setenv("AGENT_RUNNER_EXPERIMENTS_FILE", "")
	t.Setenv("OMNI_EXPERIMENT", "")
	e := expEnv{dir: dir, quota: filepath.Join(dir, "quota.json"), models: filepath.Join(dir, "models.json"), exps: filepath.Join(dir, "experiments.json")}
	data, err := json.Marshal(provider.DefaultModelConfig())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.models, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e expEnv) common() []string {
	return []string{"--cwd", e.dir, "--quota-file", e.quota, "--models-file", e.models, "--experiments-file", e.exps}
}

func (e expEnv) admin() []string {
	return []string{"--quota-file", e.quota, "--models-file", e.models, "--experiments-file", e.exps}
}

func cli(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errb bytes.Buffer
	code := runMain(context.Background(), args, strings.NewReader(""), &out, &errb)
	return code, out.String(), errb.String()
}

func TestExperimentLifecycle(t *testing.T) {
	e := newExpEnv(t)
	if code, _, se := cli(t, append([]string{"models", "sync"}, "--models-file", e.models, "--quota-file", e.quota)...); code != 0 {
		t.Fatalf("models sync: %d %s", code, se)
	}
	code, out, se := cli(t, append([]string{"experiment", "start", "builder-effort-ab", "--target", "150", "--days", "28"}, e.admin()...)...)
	if code != 0 {
		t.Fatalf("start: %d %s", code, se)
	}
	var rep experimentStatusReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatal(err)
	}
	if rep.Active == nil || rep.Active.ID != "builder-effort-ab" || rep.Active.TargetPerArm != 150 || rep.DaysRemaining == nil {
		t.Fatalf("start report = %+v", rep)
	}
	if rep.ConfigHashMatch == nil || !*rep.ConfigHashMatch {
		t.Errorf("config hash should match: %+v", rep.ConfigHashMatch)
	}

	code, out, se = cli(t, append([]string{"experiment", "status"}, e.admin()...)...)
	if code != 0 || !strings.Contains(out, `"builder-effort-ab"`) {
		t.Fatalf("status: %d %s %s", code, out, se)
	}
	code, out, se = cli(t, append([]string{"status"}, e.admin()...)...)
	if code != 0 || !strings.Contains(out, `"experiment"`) || !strings.Contains(out, `"builder-effort-ab"`) {
		t.Fatalf("top-level status: %d %s %s", code, out, se)
	}

	before, _ := os.ReadFile(e.exps)
	if code, _, se := cli(t, "models", "sync", "--models-file", e.models, "--quota-file", e.quota); code != 0 {
		t.Fatalf("sync: %d %s", code, se)
	}
	after, _ := os.ReadFile(e.exps)
	if !bytes.Equal(before, after) {
		t.Error("models sync changed experiments.json")
	}

	code, out, se = cli(t, append([]string{"experiment", "stop"}, e.admin()...)...)
	if code != 0 {
		t.Fatalf("stop: %d %s", code, se)
	}
	rep = experimentStatusReport{}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || rep.Active != nil {
		t.Fatalf("stop report = %+v err=%v", rep, err)
	}
	cfg, err := experiment.LoadConfig(e.exps)
	if err != nil || cfg.Active != nil {
		t.Fatalf("config after stop = %+v %v", cfg, err)
	}
}

func TestExperimentStartValidation(t *testing.T) {
	e := newExpEnv(t)
	for _, args := range [][]string{
		{"experiment", "start"},
		{"experiment", "start", "nope"},
		{"experiment", "start", "builder-effort-ab", "--days", "-1"},
		{"experiment", "start", "builder-effort-ab", "--target", "-1"},
		{"experiment", "bogus"},
	} {
		if code, _, _ := cli(t, append(args, e.admin()...)...); code != 2 {
			t.Errorf("%v exit = %d, want 2", args, code)
		}
	}
}

func TestExperimentStartDays(t *testing.T) {
	for _, tc := range []struct {
		name string
		flag []string
		days int // Zero indicates a rejected value.
	}{
		{"zero", []string{"--days", "0"}, 0},
		{"negative", []string{"--days", "-1"}, 0},
		{"over limit", []string{"--days", "91"}, 0},
		{"minimum", []string{"--days", "1"}, 1},
		{"maximum", []string{"--days", "90"}, 90},
		{"default", nil, 28},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExpEnv(t)
			t.Setenv("HOME", e.dir)
			args := append([]string{"experiment", "start", "builder-effort-ab"}, tc.flag...)
			code, out, stderr := cli(t, append(args, e.admin()...)...)
			if tc.days == 0 {
				if code != 2 || !strings.Contains(out+stderr, "--days must be between 1 and 90") {
					t.Fatalf("start = %d, stdout=%q, stderr=%q", code, out, stderr)
				}
				if _, err := os.Stat(e.exps); !os.IsNotExist(err) {
					t.Errorf("rejected start config stat = %v, want no file", err)
				}
				return
			}
			if code != 0 {
				t.Fatalf("start = %d, stdout=%q, stderr=%q", code, out, stderr)
			}
			cfg, err := experiment.LoadConfig(e.exps)
			if err != nil || cfg.Active == nil {
				t.Fatalf("load config = %+v, %v", cfg, err)
			}
			if got, want := cfg.Active.ExpiresAt.Sub(cfg.Active.StartedAt), time.Duration(tc.days)*24*time.Hour; got != want {
				t.Errorf("expiry duration = %v, want %v", got, want)
			}
		})
	}
}

const testApproval = `{"verdict":"approve","summary":"ok","findings":[],"inspected_scope":["main.go"],"unverified_areas":[]}`

func gitRepo(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %s %v", out, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("original"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// stubRunner installs a newRunner whose providers approve critic calls and
// "build" by rewriting main.go. onCall (optional) sees every provider request.
func stubRunner(t *testing.T, dir string, onCall func(name string, req provider.Request)) *[]*runner.Runner {
	t.Helper()
	var runners []*runner.Runner
	orig := newRunner
	t.Cleanup(func() { newRunner = orig })
	newRunner = func(store *quota.Store) *runner.Runner {
		mk := func(name string) runner.Executor {
			return fakeCLIExecutor{fn: func(_ context.Context, req provider.Request) provider.Result {
				if onCall != nil {
					onCall(name, req)
				}
				if req.Schema != nil {
					return provider.Result{Response: testApproval}
				}
				_ = os.WriteFile(filepath.Join(dir, "main.go"), []byte("built-"+name), 0o600)
				return provider.Result{Response: "ok"}
			}}
		}
		r := &runner.Runner{Store: store, Providers: map[string]runner.Executor{"codex": mk("codex"), "claude": mk("claude"), "agy": mk("agy")}}
		runners = append(runners, r)
		return r
	}
	return &runners
}

// startedExperiments returns the experiment_id of every workflow_started event.
func startedExperiments(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read telemetry: %v", err)
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var env telemetry.Envelope
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			t.Fatal(err)
		}
		if env.WorkflowStarted != nil {
			ids = append(ids, env.WorkflowStarted.ExperimentID)
		}
	}
	return ids
}

func ledgerFiles(e expEnv) []string {
	var names []string
	ents, _ := os.ReadDir(filepath.Join(e.dir, "experiments"))
	for _, ent := range ents {
		names = append(names, ent.Name())
	}
	return names
}

func TestExperimentIsolation(t *testing.T) {
	e := newExpEnv(t)
	gitRepo(t, e.dir)
	t.Setenv("OMNI_PARENT_WORKFLOW_ID", "")
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	if code, _, se := cli(t, append([]string{"experiment", "start", "builder-effort-ab"}, e.admin()...)...); code != 0 {
		t.Fatalf("start: %d %s", code, se)
	}
	runners := stubRunner(t, e.dir, nil)

	// invoke runs one CLI command to success and reports whether an experiment
	// store was attached and which experiment IDs the workflows carried.
	invoke := func(args ...string) (store bool, ids []string) {
		t.Helper()
		tel := filepath.Join(t.TempDir(), "events.jsonl")
		t.Setenv("OMNI_TELEMETRY_PATH", tel)
		*runners = nil
		code, out, se := cli(t, append(args, e.common()...)...)
		if code != 0 {
			t.Fatalf("%v: exit %d out=%s stderr=%s", args, code, out, se)
		}
		if len(*runners) != 1 {
			t.Fatalf("%v: %d runners", args, len(*runners))
		}
		store = (*runners)[0].ExperimentStore != nil
		if _, err := os.Stat(tel); err == nil {
			ids = startedExperiments(t, tel)
		}
		return store, ids
	}
	assertOff := func(name string, store bool, ids []string) {
		t.Helper()
		if store {
			t.Errorf("%s: experiment store attached", name)
		}
		for _, id := range ids {
			if id != "" {
				t.Errorf("%s: workflow carried experiment %q", name, id)
			}
		}
	}

	for _, cmd := range []string{"run", "review", "dual", "route"} {
		store, ids := invoke(cmd, "hi")
		assertOff(cmd, store, ids)
	}
	if names := ledgerFiles(e); len(names) != 0 {
		t.Errorf("non-refine commands wrote experiment ledgers: %v", names)
	}

	refine := func(extra ...string) (bool, []string) {
		return invoke(append([]string{"refine", "hi", "--tier", "balanced", "--verify", "true"}, extra...)...)
	}
	store, ids := refine()
	if !store || len(ids) == 0 || ids[0] != "builder-effort-ab" {
		t.Errorf("refine: store=%v ids=%v, want builder-effort-ab", store, ids)
	}
	if names := ledgerFiles(e); len(names) == 0 {
		t.Error("refine wrote no experiment ledger")
	}

	store, ids = refine("--experiment=off")
	assertOff("--experiment=off", store, ids)
	t.Setenv("OMNI_EXPERIMENT", "off")
	store, ids = refine()
	assertOff("OMNI_EXPERIMENT=off", store, ids)
	store, ids = refine("--experiment=builder-effort-ab")
	if !store || len(ids) == 0 || ids[0] != "builder-effort-ab" {
		t.Errorf("explicit flag over env off: store=%v ids=%v", store, ids)
	}
}

// TestRefineCriticTierAutoPairRoutingCLI drives the CLI with --critic-tier
// omitted (default "auto") under pair-routing-ab with Claude cooled down.
func TestRefineCriticTierAutoPairRoutingCLI(t *testing.T) {
	e := newExpEnv(t)
	gitRepo(t, e.dir)
	t.Setenv("OMNI_PARENT_WORKFLOW_ID", "")
	t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
	t.Setenv("OMNI_TELEMETRY_PATH", filepath.Join(t.TempDir(), "events.jsonl"))
	if code, _, se := cli(t, append([]string{"experiment", "start", "pair-routing-ab"}, e.admin()...)...); code != 0 {
		t.Fatalf("start: %d %s", code, se)
	}
	cfg, err := experiment.LoadConfig(e.exps)
	if err != nil || cfg.Active == nil {
		t.Fatalf("load config: %+v %v", cfg, err)
	}
	spec, _ := experiment.Lookup("pair-routing-ab")
	resolved, err := filepath.EvalSymlinks(e.dir)
	if err != nil {
		t.Fatal(err)
	}
	fp := telemetry.Fingerprint("workspace", resolved)
	var prompt string
	for i := 0; i < 1000 && prompt == ""; i++ {
		p := fmt.Sprintf("research and synthesize architecture options %d", i)
		if arm, _ := experiment.AssignArm(spec, cfg.Active.Salt, experiment.TaskUnitKey(fp, p)); arm == "pair:codex_builder" {
			prompt = p
		}
	}
	if prompt == "" {
		t.Fatal("no prompt for pair:codex_builder arm")
	}
	store := &quota.Store{Path: e.quota}
	for _, m := range []string{"claude-sonnet-5-5", "claude-opus-5-5"} {
		if err := store.Record(context.Background(), "claude", m, quota.QuotaExhausted, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	criticProvider, criticModel := "", ""
	stubRunner(t, e.dir, func(name string, req provider.Request) {
		if req.Schema != nil {
			mu.Lock()
			criticProvider, criticModel = name, req.Model
			mu.Unlock()
		}
	})
	code, out, se := cli(t, append([]string{"refine", prompt, "--tier", "fast", "--verify", "true"}, e.common()...)...)
	if code != 0 {
		t.Fatalf("refine: %d out=%s stderr=%s", code, out, se)
	}
	if criticProvider != "agy" || criticModel != "gemini-4-neon-high" {
		t.Errorf("critic = %s/%s, want agy/gemini-4-neon-high\n%s", criticProvider, criticModel, out)
	}
}

func TestExperimentFlagValidation(t *testing.T) {
	e := newExpEnv(t)
	orig := newRunner
	t.Cleanup(func() { newRunner = orig })
	newRunner = func(store *quota.Store) *runner.Runner {
		exec := fakeCLIExecutor{fn: func(context.Context, provider.Request) provider.Result { return provider.Result{Response: "ok"} }}
		return &runner.Runner{Store: store, Providers: map[string]runner.Executor{"codex": exec, "claude": exec, "agy": exec}}
	}
	code, out, _ := cli(t, append([]string{"refine", "--experiment=does-not-exist", "hi"}, e.common()...)...)
	if code != 2 || !strings.Contains(out, "contract_error") {
		t.Errorf("flag unknown: code=%d out=%s", code, out)
	}
	t.Setenv("OMNI_EXPERIMENT", "does-not-exist")
	code, _, se := cli(t, append([]string{"run", "hi"}, e.common()...)...)
	if code == 2 || !strings.Contains(se, "ignoring unknown experiment") {
		t.Errorf("env unknown: code=%d stderr=%s", code, se)
	}
}

func TestExperimentsFileIsolation(t *testing.T) {
	for _, tc := range []struct {
		name, content string
	}{
		{"corrupt", "{not json"},
		{"unknown id", `{"active":{"id":"does-not-exist","version":1}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExpEnv(t)
			gitRepo(t, e.dir)
			t.Setenv("OMNI_PARENT_WORKFLOW_ID", "")
			t.Setenv("OMNI_ROOT_WORKFLOW_ID", "")
			stubRunner(t, e.dir, nil)
			if err := os.WriteFile(e.exps, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			refine := func(extra ...string) int {
				args := append([]string{"refine", "hi", "--tier", "fast", "--verify", "true"}, extra...)
				code, _, _ := cli(t, append(args, e.common()...)...)
				return code
			}
			if code := refine(); code != 2 {
				t.Errorf("refine without opt-out = %d, want 2", code)
			}
			if code := refine("--experiment=off"); code != 0 {
				t.Errorf("refine --experiment=off = %d, want 0", code)
			}
			if code, out, se := cli(t, append([]string{"run", "hi"}, e.common()...)...); code != 0 {
				t.Errorf("run = %d, want 0\n%s%s", code, out, se)
			}
			if code, out, se := cli(t, append([]string{"experiment", "stop"}, e.admin()...)...); code != 0 {
				t.Fatalf("experiment stop = %d, want 0\n%s%s", code, out, se)
			}
			if _, err := experiment.LoadConfig(e.exps); err != nil {
				t.Errorf("LoadConfig after stop: %v", err)
			}
		})
	}
}

func TestTelemetryReportExperimentsDir(t *testing.T) {
	e := newExpEnv(t)
	dir := filepath.Join(e.dir, "experiments")
	spec, _ := experiment.Lookup("pair-routing-ab")
	st := experiment.Store{Dir: dir}
	now := time.Now().UTC()
	for i, arm := range []string{"pair:default", "pair:codex_builder"} {
		err := st.AppendOutcome(context.Background(), experiment.OutcomeRecord{
			Timestamp: now.Add(-time.Minute).Format(time.RFC3339Nano), WorkflowID: "wf-" + arm, TaskKeyFP: "t" + string(rune('a'+i)),
			ExperimentID: spec.ID, Version: spec.Version, Arm: arm, Subcommand: "refine", OK: true, StopReason: "converged",
			TreatmentDelivered: true, Attempts: 1, Rounds: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	logPath := filepath.Join(e.dir, "events.jsonl")
	if err := os.WriteFile(logPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, se := cli(t, "telemetry", "report", "--telemetry-file", logPath, "--experiments-dir", dir)
	if code != 0 || !strings.Contains(out, "Experiment Summaries") || !strings.Contains(out, "pair-routing-ab") {
		t.Fatalf("report: %d %s %s", code, out, se)
	}
}
