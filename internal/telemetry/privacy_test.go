package telemetry

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

var allowedTags = map[string]bool{"enum": true, "hex": true, "version": true, "slug": true, "arm": true, "rfc3339": true, "human_outcome": true}

func walkType(t *testing.T, typ reflect.Type, path string, seen map[reflect.Type]bool) {
	t.Helper()
	switch typ.Kind() {
	case reflect.Ptr, reflect.Slice, reflect.Array:
		walkType(t, typ.Elem(), path, seen)
	case reflect.Map, reflect.Interface:
		t.Errorf("%s: maps/interfaces are not allowed in telemetry types", path)
	case reflect.Struct:
		if seen[typ] {
			return
		}
		seen[typ] = true
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			if !f.IsExported() {
				continue
			}
			p := path + "." + f.Name
			ft := f.Type
			for ft.Kind() == reflect.Ptr || ft.Kind() == reflect.Slice {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.String {
				if tag := f.Tag.Get("telemetry"); !allowedTags[tag] {
					t.Errorf("%s: string field lacks valid telemetry tag (got %q)", p, tag)
				}
				continue
			}
			walkType(t, f.Type, p, seen)
		}
	}
}

func TestEnvelopeStringFieldsAreTagged(t *testing.T) {
	walkType(t, reflect.TypeOf(Envelope{}), "Envelope", map[reflect.Type]bool{})
}

func TestHumanOutcomeValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("OMNI_TELEMETRY_PATH", path)
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(filepath.Dir(path), "key"))
	t.Setenv("OMNI_TELEMETRY", "on")
	t.Setenv("TOKEN_LEDGER_DISABLE", "0")
	const workflowID = "wf-0123456789abcdef"
	for outcome, want := range map[string]string{
		"shipped": "disposition", "reverted": "disposition",
		"checked_clean": "correctness", "silent_bug": "correctness",
		"critic_ok": "critic_quality", "critic_noise": "critic_quality",
		"": "", "private_text": "", "SHIPPED": "", "shipped ": "", "customer report": "",
	} {
		env := Envelope{Type: EventHumanOutcome, WorkflowID: workflowID, HumanOutcome: &HumanOutcomePayload{Outcome: outcome}}
		valid := want != ""
		if got := HumanOutcomeDimension(outcome); got != want || IsValidHumanOutcome(outcome) != valid {
			t.Errorf("outcome %q has dimension %q, want %q", outcome, got, want)
		}
		if err := Validate(env); (err == nil) != valid {
			t.Errorf("Validate outcome %q = %v, want valid = %t", outcome, err, valid)
		}
		if err := EmitRequired(env); (err == nil) != valid {
			t.Errorf("EmitRequired outcome %q = %v, want valid = %t", outcome, err, valid)
		}
	}
	for _, env := range []Envelope{
		{Type: EventHumanOutcome, WorkflowID: workflowID},
		{Type: EventHumanOutcome, HumanOutcome: &HumanOutcomePayload{Outcome: "shipped"}},
		{Type: EventWorkflowStarted, WorkflowID: workflowID, HumanOutcome: &HumanOutcomePayload{Outcome: "shipped"}},
		{Type: EventHumanOutcome, WorkflowID: workflowID, HumanOutcome: &HumanOutcomePayload{Outcome: "shipped"}, WorkflowStarted: &WorkflowStartedPayload{Arm: "private_arm"}},
	} {
		if err := EmitRequired(env); err == nil {
			t.Errorf("accepted invalid human outcome envelope: %+v", env)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 6 || strings.Contains(string(data), "private_") {
		t.Fatalf("unexpected telemetry events:\n%s", data)
	}
}

func TestFingerprintDeterminismAndDomainSeparation(t *testing.T) {
	a := Fingerprint("d1", "value")
	if a != Fingerprint("d1", "value") || len(a) != 32 {
		t.Fatalf("not deterministic/32-hex: %q", a)
	}
	if a == Fingerprint("d2", "value") {
		t.Fatal("domains not separated")
	}
	if Fingerprint("d1", "") != "" {
		t.Fatal("empty value must map to empty")
	}
	f := FindingFingerprint("a.go", "bug", "title")
	if len(f) != 12 || f != FindingFingerprint("a.go", "bug", "title") || f == FindingFingerprint("a.go", "bug", "other") {
		t.Fatalf("bad finding fingerprint %q", f)
	}
	if len(KeyID()) != 8 {
		t.Fatalf("bad key id %q", KeyID())
	}
}

func TestKeyFilePermissionsAndPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "telemetry.key")
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", path)
	id := KeyID()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != 32 {
		t.Fatalf("mode=%v size=%d", info.Mode().Perm(), info.Size())
	}
	keyMu.Lock()
	haveKey = false
	keyMu.Unlock()
	if KeyID() != id {
		t.Fatal("key not reloaded from file")
	}
}

func TestSanitizeIdentifier(t *testing.T) {
	cases := map[string]string{
		"":                      "",
		"ok.id:1/a@b-c_d":       "ok.id:1/a@b-c_d",
		"has space":             "invalid_identifier",
		"semi;colon":            "invalid_identifier",
		strings.Repeat("a", 65): "invalid_identifier",
		strings.Repeat("a", 64): strings.Repeat("a", 64),
	}
	for in, want := range cases {
		if got := SanitizeIdentifier(in); got != want {
			t.Errorf("SanitizeIdentifier(%q)=%q want %q", in, got, want)
		}
	}
	if SanitizeProgramName("/usr/bin/go") != "go" || SanitizeProgramName("/x/Bad Name") != "other" {
		t.Error("SanitizeProgramName")
	}
}

func TestNormalizeErrorCode(t *testing.T) {
	cases := []struct {
		msg, class string
		code       int
		timedOut   bool
		stop, want string
	}{
		{"", "", 429, false, "", CodeHTTP429},
		{"", "", 403, false, "", CodeHTTP401403},
		{"quota exhausted", "", 1, false, "", CodeQuotaExhausted},
		{"exec: executable file not found in $PATH", "", 127, false, "", CodeBinaryMissing},
		{"", "", 1, true, "", CodeTimeoutPhase},
		{"", "", 1, true, "overall deadline", CodeTimeoutOverall},
		{"context cancelled", "", 1, false, "", CodeCancelled},
		{"", "schema_invalid", 1, false, "", CodeSchemaInvalid},
		{"secret path /home/u/x", "", 1, false, "", CodeOther},
		// Rollback / cleanup failures win over cancel and timeout.
		{"rollback failed after context cancelled", "", 1, false, "", CodeRollbackFailed},
		{"", "cancelled", 1, false, "rollback failed", CodeRollbackFailed},
		{"rollback failed", "", 124, true, "", CodeRollbackFailed},
		{"critic mutation detected; context cancelled", "", 1, false, "", CodeCriticMutation},
		{"protected path touched; deadline exceeded", "", 1, true, "", CodeProtectedPathViolation},
		{"rollback failed", "schema_invalid", 1, false, "", CodeRollbackFailed},
		// Timeout beats cancel.
		{"context cancelled", "", 124, true, "overall deadline", CodeTimeoutOverall},
		{"context cancelled", "", 124, true, "", CodeTimeoutPhase},
		// Contradiction and killed providers.
		{"verdict contradicts findings", "", 1, false, "", CodeReviewContradiction},
		{"", "", 137, false, "", CodeProviderKilled},
		{"", "", 143, false, "", CodeProviderKilled},
		{"", "", 137, true, "", CodeTimeoutPhase},
		{"context cancelled", "", 143, false, "", CodeCancelled},
	}
	for _, code := range []string{
		CodeMaxRounds, CodeVerifyFailed, CodeUnresolvedFindings, CodeProviderError, CodeMaxTokens,
		CodeNoOrthogonal, CodeTransientExecError, CodeRateLimited, CodeAdapterError,
		CodeAuthOrBinaryError, CodeContractError, CodeInvalidRequest, CodeProviderKilled,
	} {
		cases = append(cases,
			struct {
				msg, class string
				code       int
				timedOut   bool
				stop, want string
			}{"", strings.ToUpper(code), 1, false, "", code},
			struct {
				msg, class string
				code       int
				timedOut   bool
				stop, want string
			}{"", "", 1, false, strings.ToUpper(code), code},
		)
	}
	for _, c := range cases {
		if got := NormalizeErrorCode(c.msg, c.class, c.code, c.timedOut, c.stop); got != c.want {
			t.Errorf("%+v => %q", c, got)
		}
	}
}

func TestSlugLengthLimit(t *testing.T) {
	for _, c := range []struct {
		n    int
		want bool
	}{{32, true}, {33, true}, {64, true}, {65, false}} {
		s := strings.Repeat("a", c.n)
		if got := slugRe.MatchString(s); got != c.want {
			t.Errorf("slugRe(len %d)=%v want %v", c.n, got, c.want)
		}
		if err := validateString(s, "slug", "x"); (err == nil) != c.want {
			t.Errorf("validateString(len %d) err=%v", c.n, err)
		}
	}
}

func TestEmitterConcurrentAppendBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "v1", "events.jsonl")
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	em := &Emitter{Path: path}
	var cands []RouteCandidate
	for i := 0; i < 200; i++ {
		cands = append(cands, RouteCandidate{Provider: "provider", Model: "model-name", Rank: i})
	}
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			err := em.Emit(Envelope{Type: EventRouteDecided, RouteDecided: &RouteDecidedPayload{Role: "worker", Candidates: cands}})
			if err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	n := 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		n++
		if len(sc.Bytes())+1 > MaxEventBytes {
			t.Fatalf("line too long: %d", len(sc.Bytes()))
		}
		var env Envelope
		if err := json.Unmarshal(sc.Bytes(), &env); err != nil {
			t.Fatal(err)
		}
		if env.SchemaVersion != SchemaVersion || len(env.RouteDecided.Candidates) == 0 {
			t.Fatalf("bad envelope %+v", env)
		}
	}
	if n != 20 {
		t.Fatalf("got %d lines", n)
	}
}

func TestNewRefineExperimentFieldsValidate(t *testing.T) {
	pass := true
	env := Envelope{
		SchemaVersion: SchemaVersion, Type: EventWorkflowFinished, Timestamp: "2026-01-01T00:00:00Z", KeyID: "abcd1234",
		WorkflowStarted: &WorkflowStartedPayload{Subcommand: "refine", TaskKeyFP: "deadbeef", ExperimentVersion: 1, IneligibleReason: "no_verify", ConfigHash: "abc123"},
		WorkflowFinished: &WorkflowFinishedPayload{
			Outcome: "ok", VerifyConfigured: true, RealizedBuilder: "codex", RealizedBuilderModel: "gpt-6-astra",
			RealizedCritic: "claude", RealizedCriticModel: "claude-opus-5-5", FirstPassVerifyPassed: &pass, SelfRepairs: 1, ConfigHash: "abc123",
		},
		VerifyFinished: &VerifyFinishedPayload{Program: "go", Phase: "first_pass", Round: 2},
	}
	if err := validate(reflect.ValueOf(env), "Envelope"); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	bad := env
	bp := *env.WorkflowStarted
	bp.TaskKeyFP = "not hex!"
	bad.WorkflowStarted = &bp
	if err := validate(reflect.ValueOf(bad), "Envelope"); err == nil {
		t.Fatal("non-hex task_key_fp accepted")
	}
}

func TestEmitterConcurrentRotationUnderFlock(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	path := filepath.Join(t.TempDir(), "events.jsonl")
	// Separate emitters share only the file lock, like separate processes.
	var wg sync.WaitGroup
	for g := 0; g < 6; g++ {
		em := &Emitter{Path: path, maxFileBytes: 1500}
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				env := Envelope{Type: EventWorkflowStarted, WorkflowID: "wf-a", WorkflowStarted: &WorkflowStartedPayload{Subcommand: "run"}}
				if err := em.Emit(env); err != nil {
					t.Error(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	total := 0
	for _, p := range []string{path, path + ".1"} {
		f, err := os.Open(p)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			t.Fatal(err)
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var env Envelope
			if err := json.Unmarshal(sc.Bytes(), &env); err != nil || env.Type != EventWorkflowStarted {
				t.Fatalf("malformed line in %s: %q (%v)", p, sc.Text(), err)
			}
			total++
		}
		f.Close()
	}
	if total == 0 {
		t.Fatal("no events written")
	}
}

func TestExistingKeyPermissionsTightened(t *testing.T) {
	path := filepath.Join(t.TempDir(), "telemetry.key")
	key := make([]byte, keyLen)
	for i := range key {
		key[i] = byte(i + 1)
	}
	if err := os.WriteFile(path, key, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadOrCreateKey(path)
	if err != nil || string(got) != string(key) {
		t.Fatalf("key=%x err=%v", got, err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	// A symlink is not a regular file and must be refused.
	link := filepath.Join(filepath.Dir(path), "link.key")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readKey(link); err == nil {
		t.Fatal("symlinked key accepted")
	}
}

func TestEmitRejectsSensitiveValues(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	path := filepath.Join(t.TempDir(), "events.jsonl")
	em := &Emitter{Path: path}
	secret := "/home/user/secret project"
	cases := []Envelope{
		{Type: EventWorkflowStarted, WorkflowStarted: &WorkflowStartedPayload{Subcommand: secret}},
		{Type: EventWorkflowStarted, WorkflowStarted: &WorkflowStartedPayload{Subcommand: "run", WorkspaceFingerprint: "not-hex!"}},
		{Type: EventAttemptFinished, AttemptFinished: &AttemptFinishedPayload{Provider: "p", Model: "m", ErrorCode: "Has Space"}},
		{Type: EventRouteDecided, RouteDecided: &RouteDecidedPayload{Role: "w", Candidates: []RouteCandidate{{Provider: "p", Model: secret}}}},
		{Type: EventRouteDecided, RouteDecided: &RouteDecidedPayload{Role: "w", Candidates: []RouteCandidate{{Provider: "p", Model: "m", Arm: secret}}}},
		{Type: EventWorkflowStarted, WorkflowStarted: &WorkflowStartedPayload{Subcommand: "run", Arm: secret}},
		{Type: EventWorkflowStarted, WorkflowID: secret},
		{Type: EventWorkflowStarted, Timestamp: "yesterday"},
	}
	for i, env := range cases {
		err := em.Emit(env)
		if err == nil {
			t.Errorf("case %d: sensitive value accepted", i)
			continue
		}
		if strings.Contains(err.Error(), "secret") {
			t.Errorf("case %d: error leaks value: %v", i, err)
		}
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("rejected events were written (stat err=%v)", err)
	}
	ok := Envelope{Type: EventWorkflowStarted, WorkflowStarted: &WorkflowStartedPayload{Subcommand: "run"}}
	if err := em.Emit(ok); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
}

func TestDisableOverridesExplicitPaths(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
	}{
		{
			name: "TOKEN_LEDGER_DISABLE=1",
			env:  map[string]string{"TOKEN_LEDGER_DISABLE": "1"},
		},
		{
			name: "OMNI_TELEMETRY=off",
			env:  map[string]string{"OMNI_TELEMETRY": "OFF"},
		},
		{
			name: "OMNI_TELEMETRY=none",
			env:  map[string]string{"OMNI_TELEMETRY": "none"},
		},
		{
			name: "OMNI_TELEMETRY=false",
			env:  map[string]string{"OMNI_TELEMETRY": "False"},
		},
		{
			name: "AGENT_RUNNER_TELEMETRY=0",
			env:  map[string]string{"AGENT_RUNNER_TELEMETRY": "0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyFile := filepath.Join(t.TempDir(), "telemetry.key")
			envDir := t.TempDir()
			envPath := filepath.Join(envDir, "env.jsonl")
			derivedKeyFile := filepath.Join(envDir, "telemetry.key")
			fieldPath := filepath.Join(t.TempDir(), "field.jsonl")
			t.Setenv("OMNI_TELEMETRY_KEY_PATH", keyFile)
			t.Setenv("OMNI_TELEMETRY_PATH", envPath)
			t.Setenv("TOKEN_LEDGER_DISABLE", "")
			t.Setenv("OMNI_TELEMETRY", "")
			t.Setenv("AGENT_RUNNER_TELEMETRY", "")
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			if DefaultPath() != "" {
				t.Fatal("DefaultPath must be empty when disabled")
			}
			if keyPath() != "" {
				t.Fatal("keyPath must be empty when disabled")
			}
			_ = KeyID()
			_ = Fingerprint("repo", "example")
			t.Setenv("OMNI_TELEMETRY_KEY_PATH", "")
			_ = KeyID()
			_ = Fingerprint("repo", "example")
			env := Envelope{Type: EventWorkflowStarted}
			for _, em := range []*Emitter{{}, {Path: fieldPath}} {
				if err := em.Emit(env); err != nil {
					t.Fatal(err)
				}
			}
			for _, p := range []string{envPath, fieldPath, keyFile, derivedKeyFile} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("%s written while disabled (stat err=%v)", p, err)
				}
			}
		})
	}

	keyFile := filepath.Join(t.TempDir(), "telemetry.key")
	fieldPath := filepath.Join(t.TempDir(), "field.jsonl")
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", keyFile)
	t.Setenv("TOKEN_LEDGER_DISABLE", "")
	t.Setenv("OMNI_TELEMETRY", "")
	t.Setenv("AGENT_RUNNER_TELEMETRY", "")
	if err := (&Emitter{Path: fieldPath}).Emit(Envelope{Type: EventWorkflowStarted}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(fieldPath); err != nil {
		t.Fatalf("explicit path ignored when enabled: %v", err)
	}
}

func TestDefaultAndKeyPathsCleanVsLegacyHome(t *testing.T) {
	t.Run("clean home defaults under StateDir/telemetry", func(t *testing.T) {
		home := t.TempDir()
		xdg := filepath.Join(home, "xdg-cfg")
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("OMNI_HOME", "")
		t.Setenv("AGENT_RUNNER_HOME", "")
		t.Setenv("OMNI_TELEMETRY_PATH", "")
		t.Setenv("OMNI_TELEMETRY_KEY_PATH", "")
		t.Setenv("TOKEN_LEDGER_DISABLE", "")
		t.Setenv("OMNI_TELEMETRY", "")
		t.Setenv("AGENT_RUNNER_TELEMETRY", "")

		cfgDir, err := os.UserConfigDir()
		if err != nil {
			t.Fatalf("os.UserConfigDir() = %v", err)
		}
		wantEvents := filepath.Join(cfgDir, "omni", "telemetry", "v1", "events.jsonl")
		wantKey := filepath.Join(cfgDir, "omni", "telemetry", "telemetry.key")
		if got := defaultPath(false); got != wantEvents {
			t.Fatalf("defaultPath(false) = %q, want %q", got, wantEvents)
		}
		if got := resolveKeyPath(false); got != wantKey {
			t.Fatalf("resolveKeyPath(false) = %q, want %q", got, wantKey)
		}
	})

	t.Run("legacy token-ledger/telemetry dir preserved", func(t *testing.T) {
		home := t.TempDir()
		xdg := filepath.Join(home, "xdg-cfg")
		legacyTelemetry := filepath.Join(home, ".local", "share", "token-ledger", "telemetry")
		if err := os.MkdirAll(legacyTelemetry, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("OMNI_HOME", "")
		t.Setenv("AGENT_RUNNER_HOME", "")
		t.Setenv("OMNI_TELEMETRY_PATH", "")
		t.Setenv("OMNI_TELEMETRY_KEY_PATH", "")
		t.Setenv("TOKEN_LEDGER_DISABLE", "")
		t.Setenv("OMNI_TELEMETRY", "")
		t.Setenv("AGENT_RUNNER_TELEMETRY", "")

		wantEvents := filepath.Join(legacyTelemetry, "v1", "events.jsonl")
		wantKey := filepath.Join(home, ".local", "share", "token-ledger", "telemetry.key")
		if got := defaultPath(false); got != wantEvents {
			t.Fatalf("defaultPath(false) = %q, want %q", got, wantEvents)
		}
		if got := resolveKeyPath(false); got != wantKey {
			t.Fatalf("resolveKeyPath(false) = %q, want %q", got, wantKey)
		}
	})

	t.Run("OMNI_HOME overrides legacy token-ledger/telemetry dir", func(t *testing.T) {
		home := t.TempDir()
		omniHome := filepath.Join(home, "custom-omni-home")
		legacyTelemetry := filepath.Join(home, ".local", "share", "token-ledger", "telemetry")
		if err := os.MkdirAll(legacyTelemetry, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("OMNI_HOME", omniHome)
		t.Setenv("AGENT_RUNNER_HOME", "")
		t.Setenv("OMNI_TELEMETRY_PATH", "")
		t.Setenv("OMNI_TELEMETRY_KEY_PATH", "")
		t.Setenv("TOKEN_LEDGER_DISABLE", "")
		t.Setenv("OMNI_TELEMETRY", "")
		t.Setenv("AGENT_RUNNER_TELEMETRY", "")

		wantEvents := filepath.Join(omniHome, "telemetry", "v1", "events.jsonl")
		wantKey := filepath.Join(omniHome, "telemetry", "telemetry.key")
		if got := defaultPath(false); got != wantEvents {
			t.Fatalf("defaultPath(false) = %q, want %q", got, wantEvents)
		}
		if got := resolveKeyPath(false); got != wantKey {
			t.Fatalf("resolveKeyPath(false) = %q, want %q", got, wantKey)
		}
	})
}

func TestSharedOversizedPayloadNotMutated(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	em := &Emitter{Path: filepath.Join(t.TempDir(), "events.jsonl")}
	payload := &RouteDecidedPayload{Role: "worker"}
	for i := 0; i < 200; i++ {
		payload.Candidates = append(payload.Candidates, RouteCandidate{Provider: "provider", Model: "model-name", Rank: i})
		payload.Exclusions = append(payload.Exclusions, RouteExclusion{Provider: "provider", Model: "model-name", Reason: "disabled"})
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := em.Emit(Envelope{Type: EventRouteDecided, RouteDecided: payload}); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if len(payload.Candidates) != 200 || len(payload.Exclusions) != 200 {
		t.Fatalf("shared payload mutated: %d candidates, %d exclusions", len(payload.Candidates), len(payload.Exclusions))
	}
}

func TestEmitterDisabledUnderTest(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_PATH", "")
	if err := (&Emitter{}).Emit(Envelope{Type: EventWorkflowStarted}); err != nil {
		t.Fatal(err)
	}
}

func TestAttemptStartedEffortAndTierRoundTrip(t *testing.T) {
	t.Setenv("OMNI_TELEMETRY_KEY_PATH", filepath.Join(t.TempDir(), "k"))
	path := filepath.Join(t.TempDir(), "events.jsonl")
	em := &Emitter{Path: path}
	env := Envelope{
		Type:       EventAttemptStarted,
		WorkflowID: "wf-effort",
		AttemptID:  "at-effort",
		AttemptStarted: &AttemptStartedPayload{
			Role:     "builder",
			Provider: "agy",
			Model:    "gemini-4-hydrogen-high",
			Phase:    "execute",
			Effort:   "high",
			Tier:     "standard",
			Attempt:  1,
		},
	}
	if err := em.Emit(env); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Envelope
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.AttemptStarted == nil || got.AttemptStarted.Effort != "high" || got.AttemptStarted.Tier != "standard" {
		t.Fatalf("unexpected AttemptStarted round-trip: %+v", got.AttemptStarted)
	}
}
