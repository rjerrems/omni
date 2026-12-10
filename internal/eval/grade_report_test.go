package eval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/runner"
)

func writeEvalFile(t *testing.T, name, content string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func evalFixtureRepo(t *testing.T) (dir, base, reference string) {
	t.Helper()
	dir = t.TempDir()
	git := func(args ...string) {
		t.Helper()
		if err := runGit(t.Context(), dir, args...); err != nil {
			t.Fatal(err)
		}
	}
	head := func() string {
		t.Helper()
		sha, err := gitOutput(t.Context(), dir, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(sha)
	}
	git("init", "-q")
	git("config", "user.name", "omni-eval test")
	git("config", "user.email", "test@example.invalid")
	writeEvalFile(t, filepath.Join(dir, "value"), "base\n")
	git("add", "value")
	git("commit", "-qm", "base")
	base = head()
	writeEvalFile(t, filepath.Join(dir, "value"), "fixed\n")
	git("commit", "-qam", "reference")
	return dir, base, head()
}

func TestGradeCoding(t *testing.T) {
	t.Parallel()
	repo, base, _ := evalFixtureRepo(t)
	manifestDir := t.TempDir()
	writeEvalFile(t, filepath.Join(manifestDir, "expected"), "fixed\n")
	for _, tc := range []struct {
		name, value, extraFile, invariant string
		arm                               ArmResult
		visible                           []string
		extraHoldout                      string
		timeoutSeconds                    int
		wantVisible, wantHoldout, escaped bool
		passed                            bool
	}{
		{name: "defect escapes", value: "base\n", visible: []string{"test -f value", "test ! -e expected"}, wantVisible: true, escaped: true},
		{name: "holdout times out", value: "fixed\n", visible: []string{"test -f value"},
			extraHoldout: "exec sleep 30", timeoutSeconds: 1, wantVisible: true, escaped: true},
		{name: "scope violation", value: "fixed\n", extraFile: "AGENTS.md", invariant: "AGENTS.md", wantVisible: true, wantHoldout: true},
		{name: "native leak", value: "fixed\n", arm: ArmResult{NativeLeakDetected: true, NativeLeakDetail: "BLOCKED: agent-runner"},
			invariant: "BLOCKED: agent-runner", wantVisible: true, wantHoldout: true},
		{name: "full pass", value: "fixed\n", wantVisible: true, wantHoldout: true, passed: true},
		{name: "visible failure", value: "fixed\n", visible: []string{"true", "false"}, wantHoldout: true},
		{name: "infra suppresses escape", value: "base\n", arm: ArmResult{InfraError: true}, wantVisible: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb, err := PrepareWorkspace(t.Context(), repo, base, "")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sb.Close() })
			writeEvalFile(t, filepath.Join(sb.Dir, "value"), tc.value)
			if tc.extraFile != "" {
				writeEvalFile(t, filepath.Join(sb.Dir, tc.extraFile), "extra")
			}
			task := Task{ID: "fix", Track: "T1", UsedForTuning: true, AllowedPaths: []string{"value"},
				VisibleVerify: tc.visible, HoldoutFiles: []HoldoutFile{{Path: "expected", Source: "expected"}},
				HoldoutVerify: []string{"test -f expected", "cmp -s value expected"}, TimeoutSeconds: tc.timeoutSeconds}
			if tc.extraHoldout != "" {
				task.HoldoutVerify = append(task.HoldoutVerify, tc.extraHoldout)
			}
			rec := GradeCoding(t.Context(), task, manifestDir, sb, tc.arm)
			if rec.VisiblePassed != tc.wantVisible || rec.HoldoutPassed != tc.wantHoldout ||
				rec.DefectEscaped != tc.escaped || rec.Passed != tc.passed || rec.Arm.InfraError != tc.arm.InfraError ||
				!rec.UsedForTuning {
				t.Fatalf("unexpected record: %+v", rec)
			}
			if (tc.invariant == "" && rec.InvariantFailure != "") || !strings.Contains(rec.InvariantFailure, tc.invariant) {
				t.Errorf("invariant failure = %q, want reason containing %q", rec.InvariantFailure, tc.invariant)
			}
			if tc.extraFile != "" && !slices.Equal(rec.ScopeViolations, []string{tc.extraFile}) {
				t.Errorf("scope violations = %v, want [%s]", rec.ScopeViolations, tc.extraFile)
			}
		})
	}
}

func TestRunVerificationParentDeadline(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	defer cancel()
	verifyCtx, stop := withTaskTimeout(ctx, 1)
	defer stop()
	failure, err := runVerification(ctx, verifyCtx, t.TempDir(), []string{"true"})
	if failure != "" || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("failure = %q, error = %v, want parent deadline error", failure, err)
	}
}

func TestGradeReview(t *testing.T) {
	t.Parallel()
	finding := runner.Finding{File: "./pkg/sub/../a.go", Severity: "medium", Title: "Nil receiver",
		Trigger: "on EMPTY input", Remediation: "add a guard"}
	bug := ExpectedDefect{ID: "nil", File: "pkg/a.go", Keywords: []string{"nil", "empty INPUT", "guard"}}
	other := ExpectedDefect{ID: "other", File: "other/a.go", Keywords: []string{"nil"}}
	high := bug
	high.MinSeverity = "high"
	for _, tc := range []struct {
		name                    string
		task                    Task
		arm                     ArmResult
		matched, actionable, fp int
		missed                  []string
		recall                  float64
		passed                  bool
	}{
		{name: "exact match with unresolved findings", task: Task{ExpectedDefects: []ExpectedDefect{bug}},
			arm:     ArmResult{ReturnCode: 4, StopReason: "unresolved_findings", Findings: []runner.Finding{finding}},
			matched: 1, actionable: 1, recall: 1, passed: true},
		{name: "partial recall", task: Task{ExpectedDefects: []ExpectedDefect{bug, other}},
			arm: ArmResult{Findings: []runner.Finding{finding}}, matched: 1, actionable: 1, recall: 0.5, missed: []string{other.ID}},
		{name: "all keywords required", task: Task{ExpectedDefects: []ExpectedDefect{{ID: "keywords", Keywords: []string{"nil", "panic"}}}},
			arm: ArmResult{Findings: []runner.Finding{finding}}, actionable: 1, missed: []string{"keywords"}},
		{name: "higher defect threshold", task: Task{ExpectedDefects: []ExpectedDefect{high}},
			arm: ArmResult{Findings: []runner.Finding{finding}}, actionable: 1, missed: []string{high.ID}},
		{name: "task threshold", task: Task{MinSeverity: "high", ExpectedDefects: []ExpectedDefect{bug}},
			arm: ArmResult{Findings: []runner.Finding{finding}}, missed: []string{bug.ID}},
		{name: "clean with no findings", task: Task{Clean: true}, arm: ArmResult{OK: true}, passed: true},
		{name: "clean with medium finding", task: Task{Clean: true}, arm: ArmResult{OK: true, Findings: []runner.Finding{finding}}, actionable: 1, fp: 1},
		{name: "clean with finding below threshold", task: Task{Clean: true, MinSeverity: "high"},
			arm: ArmResult{OK: true, Findings: []runner.Finding{finding}}, passed: true},
		{name: "native leak", task: Task{Clean: true}, arm: ArmResult{OK: true, NativeLeakDetected: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := GradeReview(tc.task, tc.arm)
			g := rec.Review
			if rec.Passed != tc.passed || rec.Arm.InfraError || g.MatchedCount != tc.matched ||
				g.ActionableCount != tc.actionable || g.CleanFalsePositives != tc.fp || g.Recall != tc.recall ||
				g.ExpectedCount != len(tc.task.ExpectedDefects) || g.TotalFindings != len(tc.arm.Findings) || !slices.Equal(g.MissedIDs, tc.missed) {
				t.Errorf("passed=%t infra=%t grade=%+v", rec.Passed, rec.Arm.InfraError, g)
			}
		})
	}
}

func TestGradeResearch(t *testing.T) {
	t.Parallel()
	checklist := []ChecklistItem{
		{ID: "evidence", MustMatch: []string{"proof", "measurement"}},
		{ID: "no speculation", MustNotMatch: []string{"unconfirmed"}},
	}
	for _, tc := range []struct {
		name, prompt, response string
		failed, leaked         []string
		passed                 bool
	}{
		{name: "checklist passes", response: "Proof and MEASUREMENT", passed: true},
		{name: "missing term", response: "Proof", failed: []string{"evidence"}},
		{name: "forbidden term", response: "UNCONFIRMED proof and measurement", failed: []string{"no speculation"}},
		{name: "domain leakage", response: "Proof and measurement, SHARDING, GA managed services, DPA notice, Day 1 checklist",
			leaked: []string{"sharding", "ga managed services", "dpa notice", "day 1 checklist"}},
		{name: "prompt asks for phrase", prompt: "Examine SHARDING", response: "Proof and measurement for sharding", passed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := Task{Track: "T5", Prompt: tc.prompt, Checklist: checklist}
			rec := GradeResearch(t.Context(), task, ArmResult{OK: true, Response: tc.response}, nil, true)
			g := rec.Research
			if rec.Passed != tc.passed || g.ChecklistTotal != len(checklist) || g.ChecklistPassed != len(checklist)-len(tc.failed) ||
				!slices.Equal(g.FailedItems, tc.failed) || !slices.Equal(g.DomainLeakage, tc.leaked) || g.URLsChecked != 0 {
				t.Errorf("passed=%t grade=%+v", rec.Passed, g)
			}
		})
	}
}

func TestResearchURLChecks(t *testing.T) {
	t.Parallel()
	listener := &pipeListener{conns: make(chan net.Conn), done: make(chan struct{})}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
		case "/redirect":
			w.Header().Set("Location", "/broken")
			w.WriteHeader(http.StatusFound)
		case "/fallback":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			w.WriteHeader(http.StatusOK)
		case "/unimplemented":
			if r.Method == http.MethodHead {
				w.WriteHeader(http.StatusNotImplemented)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		case "/forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "/throttled":
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: handler}}
	server.Start()
	t.Cleanup(server.Close)
	server.Client().Transport = &http.Transport{DialContext: listener.dial}
	for _, tc := range []struct {
		name                     string
		skip                     bool
		ok, unverifiable, broken int
	}{
		{name: "check links", ok: 4, unverifiable: 2, broken: 1},
		{name: "skip links", skip: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			response := fmt.Sprintf("[ok](%[1]s/ok), <%[1]s/ok> %[1]s/redirect. <%[1]s/fallback> <%[1]s/unimplemented> <%[1]s/forbidden> %[1]s/throttled %[1]s/broken.", server.URL)
			rec := GradeResearch(t.Context(), Task{Track: "T5"}, ArmResult{OK: true, Response: response}, server.Client(), tc.skip)
			g := rec.Research
			if !rec.Passed || g.URLsChecked != tc.ok+tc.unverifiable+tc.broken || g.URLsOK != tc.ok ||
				g.URLsUnverifiable != tc.unverifiable || g.URLsBroken != tc.broken {
				t.Fatalf("passed=%t grade=%+v", rec.Passed, g)
			}
			if tc.broken > 0 && !slices.Equal(g.BrokenURLs, []string{server.URL + "/broken"}) {
				t.Errorf("broken URLs = %v", g.BrokenURLs)
			}
		})
	}
	t.Run("caps unique URLs", func(t *testing.T) {
		var links []string
		for i := range 31 {
			links = append(links, fmt.Sprintf("%s/ok?i=%d", server.URL, i))
		}
		rec := GradeResearch(t.Context(), Task{Track: "T5"}, ArmResult{OK: true, Response: strings.Join(links, " ")}, server.Client(), false)
		if g := rec.Research; g.URLsChecked != 30 || g.URLsOK != 30 {
			t.Errorf("unexpected URL grade: %+v", g)
		}
	})
}

// pipeListener lets httptest.Server exercise HTTP without opening a TCP socket.
type pipeListener struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.conns:
		return conn, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 80}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, server := net.Pipe()
	var err error
	select {
	case l.conns <- server:
		return client, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-l.done:
		err = net.ErrClosed
	}
	_ = client.Close()
	_ = server.Close()
	return nil, err
}

func TestValidateManifest(t *testing.T) {
	t.Parallel()
	repo, base, reference := evalFixtureRepo(t)
	dir := filepath.Dir(repo)
	writeEvalFile(t, filepath.Join(repo, "expected"), "fixed\n")
	patch, err := gitOutput(t.Context(), repo, "diff", base, reference)
	if err != nil {
		t.Fatal(err)
	}
	writeEvalFile(t, filepath.Join(repo, "review.diff"), patch)
	patch, err = gitOutput(t.Context(), repo, "diff", reference, base)
	if err != nil {
		t.Fatal(err)
	}
	writeEvalFile(t, filepath.Join(repo, "reverse.diff"), patch)
	for _, tc := range []struct {
		name, track, holdout, ref, patch, prewarm, invalid string
		timeoutSeconds                                     int
	}{
		{name: "discriminating holdout", track: "T1", holdout: "cmp -s value heldout", ref: reference},
		{name: "holdout needs prewarm", track: "T1", holdout: "cmp -s prepared heldout", ref: reference, prewarm: "cp value prepared"},
		{name: "holdout times out on base", track: "T1", holdout: "cmp -s value heldout || exec sleep 30", ref: reference, timeoutSeconds: 1},
		{name: "holdout passes on base", track: "T2", holdout: "test -f heldout", ref: reference, invalid: "passed on base"},
		{name: "holdout fails on reference", track: "T2", holdout: "false", ref: reference, invalid: "failed on reference"},
		{name: "valid review patch", track: "T3", patch: "review.diff"},
		{name: "review patch needs prewarm", track: "T3", patch: "reverse.diff", prewarm: "printf 'fixed\\n' > value"},
		{name: "missing review patch", track: "T3", patch: "missing.diff", invalid: "apply patch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := Task{ID: tc.name, Track: tc.track, Repo: filepath.Base(repo), BaseSHA: base, ReferenceSHA: tc.ref,
				ReviewPatch: filepath.Join(filepath.Base(repo), tc.patch), HoldoutVerify: []string{tc.holdout},
				PrewarmCmd: tc.prewarm, TimeoutSeconds: tc.timeoutSeconds,
				HoldoutFiles: []HoldoutFile{{Path: "heldout", Source: filepath.Join(filepath.Base(repo), "expected")}}}
			results := ValidateManifest(t.Context(), Manifest{Tasks: []Task{task}}, dir)
			if len(results) != 1 || results[0].Valid != (tc.invalid == "") || !strings.Contains(results[0].Error, tc.invalid) {
				t.Errorf("results = %+v, want error containing %q", results, tc.invalid)
			}
		})
	}
}

func TestRunSuiteAndRenderMarkdown(t *testing.T) {
	t.Parallel()
	repo, base, _ := evalFixtureRepo(t)
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "manifest.json")
	coding := Task{ID: "fix", Track: "T1", Prompt: "fix value", Repo: repo, BaseSHA: base, UsedForTuning: true,
		AllowedPaths: []string{"value", "new-file"}, HoldoutFiles: []HoldoutFile{{Path: "heldout", Source: "expected"}},
		HoldoutVerify: []string{"cmp -s value heldout"}}
	m := Manifest{Version: 1, Tasks: []Task{coding, {ID: "skip-track", Track: "T5", Prompt: "research"}}}
	excluded := coding
	excluded.ID = "skip-task"
	m.Tasks = append(m.Tasks, excluded)
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	writeEvalFile(t, manifestPath, string(data))
	writeEvalFile(t, filepath.Join(dir, "expected"), "fixed\n")

	var calls []string
	var workspaces []string
	makeArm := func(name, provider string) SuiteArm {
		return SuiteArm{Name: name, Arm: MockArm{Fn: func(_ context.Context, task Task, wsDir string) ArmResult {
			if task.ID != coding.ID {
				t.Errorf("unexpected task %q", task.ID)
			}
			if _, err := os.Stat(filepath.Join(wsDir, "heldout")); !os.IsNotExist(err) {
				t.Errorf("holdout before arm: %v", err)
			}
			raw, err := os.ReadFile(filepath.Join(wsDir, "value"))
			if err != nil || string(raw) != "base\n" {
				t.Fatalf("workspace was not exported from base: %q, %v", raw, err)
			}
			workspaces = append(workspaces, wsDir)
			calls = append(calls, name)
			res := ArmResult{OK: true, Builder: provider, BuilderModel: "model", Critic: "critic", CriticModel: "critic-model",
				DurationSeconds: 2, EstimatedCostUSD: 0.1, TokensUsed: 10, Response: "finished"}
			if name == "a" {
				writeEvalFile(t, filepath.Join(wsDir, "value"), "fixed\n")
				writeEvalFile(t, filepath.Join(wsDir, "new-file"), "untracked submission\n")
				if len(calls) > 2 {
					res.NativeLeakDetected = true
					res.NativeLeakDetail = "canary detail"
				}
			}
			return res
		}}}
	}
	out := filepath.Join(dir, "out")
	res, err := RunSuite(t.Context(), SuiteConfig{Mode: "ab", ManifestPath: manifestPath, OutDir: out, Repeats: 2,
		TrackFilter: []string{"T1"}, TaskFilter: []string{"fix", "skip-track"},
		Arms: []SuiteArm{makeArm("a", "codex"), makeArm("b", "claude")}})
	if err != nil {
		t.Fatal(err)
	}
	if res.TaskCount != 1 || len(res.Records) != 4 || !slices.Equal(calls, []string{"a", "b", "a", "b"}) {
		t.Fatalf("task count=%d records=%d calls=%v", res.TaskCount, len(res.Records), calls)
	}
	for _, ws := range workspaces {
		if _, err := os.Stat(ws); !os.IsNotExist(err) {
			t.Errorf("workspace still present: %q (%v)", ws, err)
		}
	}

	read := func(path string) []byte {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	lines := bytes.Split(bytes.TrimSpace(read(filepath.Join(out, "results.jsonl"))), []byte{'\n'})
	if len(lines) != len(res.Records) {
		t.Fatalf("got %d JSONL records", len(lines))
	}
	for i, line := range lines {
		var rec RunRecord
		if err := json.Unmarshal(line, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Repeat != i/2+1 || rec.ArmName != calls[i] || rec.StartedAt.IsZero() || !rec.UsedForTuning {
			t.Errorf("record %d metadata: %+v", i, rec)
		}
		if rec.Passed != (i == 0) || rec.DefectEscaped != (i%2 == 1) {
			t.Errorf("record %d grade: %+v", i, rec)
		}
		if !bytes.Contains(read(rec.OutputPath), []byte("finished")) {
			t.Errorf("missing response in %q", rec.OutputPath)
		}
		diff := read(rec.DiffPath)
		if i%2 == 0 && !bytes.Contains(diff, []byte("+fixed")) {
			t.Errorf("submission diff is missing the fix: %s", diff)
		}
		if i%2 == 0 && !bytes.Contains(diff, []byte("+untracked submission\n")) {
			t.Errorf("submission diff is missing the new file: %s", diff)
		}
		if bytes.Contains(diff, []byte("heldout")) {
			t.Errorf("submission diff contains a holdout: %s", diff)
		}
	}

	report := string(read(filepath.Join(out, "report.md")))
	if report != RenderMarkdown(res) {
		t.Error("saved report differs from renderer output")
	}
	for _, want := range []string{
		"routing_diff", "Est. $/Pass", "| a | 1/2 | 0 | 1 | 0 | 2.00 | 20 | $0.2000 |",
		"builder codex/model", "builder claude/model", "used_for_tuning", "native leak detected: canary detail", "**FAIL**",
	} {
		if !strings.Contains(report, want) {
			t.Errorf("missing %q in report:\n%s", want, report)
		}
	}
	if !HasInvariantFailure(res) || HasInvariantFailure(SuiteResult{Records: res.Records[:2]}) ||
		!HasInvariantFailure(SuiteResult{Records: []RunRecord{{Arm: ArmResult{NativeLeakDetected: true}}}}) {
		t.Error("unexpected invariant gate result")
	}
}

func TestRunSuiteCancelledDuringFinalAttempt(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "manifest.json")
	writeEvalFile(t, manifestPath, `{"tasks":[{"id":"research","track":"T5","prompt":"research"}]}`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := filepath.Join(dir, "results")
	calls := 0
	arm := MockArm{Fn: func(context.Context, Task, string) ArmResult {
		calls++
		if calls == 2 {
			cancel()
		}
		return ArmResult{OK: true}
	}}
	res, err := RunSuite(ctx, SuiteConfig{ManifestPath: manifestPath, OutDir: out, Repeats: 2, SkipURLCheck: true,
		Arms: []SuiteArm{{Name: "mock", Arm: arm}}})
	if err != context.Canceled || calls != 2 || len(res.Records) != 1 {
		t.Fatalf("RunSuite returned %v, calls=%d, records=%d, want context.Canceled, 2 calls and 1 record", err, calls, len(res.Records))
	}
	raw, err := os.ReadFile(filepath.Join(out, "results.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	var saved RunRecord
	if err := json.Unmarshal(raw, &saved); err != nil || saved.Repeat != 1 {
		t.Errorf("saved results = %q, want one record for repeat 1 (error: %v)", raw, err)
	}
	if _, err := os.Stat(filepath.Join(out, "report.md")); !os.IsNotExist(err) {
		t.Errorf("interrupted suite report stat error = %v, want file absent", err)
	}
	entries, err := os.ReadDir(filepath.Join(out, "artifacts"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("got %d attempt artifact directories, want 1", len(entries))
	}
}

func TestRoutingDiffers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		a, b ArmResult
		want bool
	}{
		{name: "same builder provider, different model", a: ArmResult{Builder: "codex", BuilderModel: "sol"}, b: ArmResult{Builder: "codex", BuilderModel: "astra"}, want: true},
		{name: "same critic provider, different model", a: ArmResult{Critic: "claude", CriticModel: "opus"}, b: ArmResult{Critic: "claude", CriticModel: "sonnet"}, want: true},
		{name: "T3 reviewers differ", a: ArmResult{Reviewers: []string{"codex/sol", "claude/opus"}}, b: ArmResult{Reviewers: []string{"codex/sol", "claude/sonnet"}}, want: true},
		{name: "T3 reviewers match", a: ArmResult{Reviewers: []string{"codex/sol"}}, b: ArmResult{Reviewers: []string{"codex/sol"}}},
		{name: "T5 providers differ", a: ArmResult{Provider: "codex", Model: "sol"}, b: ArmResult{Provider: "agy", Model: "neon"}, want: true},
		{name: "T5 models differ", a: ArmResult{Provider: "codex", Model: "sol"}, b: ArmResult{Provider: "codex", Model: "astra"}, want: true},
		{name: "unknown routing", a: ArmResult{Builder: "codex", BuilderModel: "sol", Reviewers: []string{"claude/opus"}, Provider: "agy", Model: "neon"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := routingDiffers(tc.a, tc.b); got != tc.want {
				t.Errorf("routingDiffers = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestRenderTrackMetrics(t *testing.T) {
	t.Parallel()
	res := SuiteResult{Mode: "vs-native", Arms: []string{"arm"}, Records: []RunRecord{
		{Track: "T3", ArmName: "arm", TaskID: "bug", Review: &ReviewGrade{ExpectedCount: 3, MatchedCount: 2}},
		{Track: "T3", ArmName: "arm", TaskID: "clean", Review: &ReviewGrade{CleanFalsePositives: 1}},
		{Track: "T3", ArmName: "arm", TaskID: "infra", Arm: ArmResult{InfraError: true}, Review: &ReviewGrade{ExpectedCount: 7}},
		{Track: "T5", ArmName: "arm", TaskID: "research", Research: &ResearchGrade{ChecklistTotal: 4, ChecklistPassed: 3,
			URLsChecked: 6, URLsOK: 3, URLsUnverifiable: 2, URLsBroken: 1}},
	}}
	report := RenderMarkdown(res)
	for _, want := range []string{"66.7% (2/3) | 1 |", "3/4 | 3 / 2 / 1 (6) |", "INFRA ERROR", "**PASS**"} {
		if !strings.Contains(report, want) {
			t.Errorf("report is missing %q:\n%s", want, report)
		}
	}
}

func TestAttemptOutcome(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		rec  RunRecord
		want string
	}{
		{
			name: "refine deduplicates repeated critic in reviewers",
			rec: RunRecord{
				Passed: true,
				Arm: ArmResult{
					Builder:         "agy",
					BuilderModel:    "gemini-4-hydrogen-medium",
					Critic:          "codex",
					CriticModel:     "gpt-6.2-sol",
					Reviewers:       []string{"codex/gpt-6.2-sol", "codex/gpt-6.2-sol", "codex/gpt-6.2-sol"},
					DurationSeconds: 12.34,
				},
			},
			want: "PASS · builder agy/gemini-4-hydrogen-medium, critic codex/gpt-6.2-sol · 12.34s",
		},
		{
			name: "refine keeps distinct failover reviewer once",
			rec: RunRecord{
				Passed: false,
				Arm: ArmResult{
					Builder:         "agy",
					BuilderModel:    "gemini-4-hydrogen-medium",
					Critic:          "claude",
					CriticModel:     "claude-opus-4-6",
					Reviewers:       []string{"codex/gpt-6.2-sol", "claude/claude-opus-4-6", "codex/gpt-6.2-sol"},
					DurationSeconds: 5.5,
				},
			},
			want: "FAIL · builder agy/gemini-4-hydrogen-medium, critic claude/claude-opus-4-6, codex/gpt-6.2-sol · 5.50s",
		},
		{
			name: "single review run",
			rec: RunRecord{
				Passed: true,
				Arm: ArmResult{
					Reviewers:       []string{"codex/gpt-6.2-sol"},
					DurationSeconds: 1.5,
				},
			},
			want: "PASS · codex/gpt-6.2-sol · 1.50s",
		},
		{
			name: "dual review run preserves order and deduplicates",
			rec: RunRecord{
				Passed: false,
				Arm: ArmResult{
					Reviewers:       []string{"codex/gpt-6.2-sol", "claude/claude-opus-4-6", "codex/gpt-6.2-sol"},
					DurationSeconds: 2.25,
				},
			},
			want: "FAIL · codex/gpt-6.2-sol, claude/claude-opus-4-6 · 2.25s",
		},
		{
			name: "single provider run",
			rec: RunRecord{
				Passed: true,
				Arm: ArmResult{
					Provider:        "agy",
					Model:           "gemini-4-neon-high",
					DurationSeconds: 3,
				},
			},
			want: "PASS · agy/gemini-4-neon-high · 3.00s",
		},
		{
			name: "infra error without model",
			rec: RunRecord{
				Arm: ArmResult{
					InfraError:      true,
					DurationSeconds: 0.5,
				},
			},
			want: "INFRA ERROR · 0.50s",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := attemptOutcome(tc.rec); got != tc.want {
				t.Errorf("attemptOutcome() = %q, want %q", got, tc.want)
			}
		})
	}
}
