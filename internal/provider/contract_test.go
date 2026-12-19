package provider

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/proc"
	"github.com/rjerrems/omni/internal/quota"
)

func readContractFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return string(data)
}

func writeFakeCLI(t *testing.T, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fake-cli")
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700)
	if err != nil {
		t.Fatalf("create fake CLI: %v", err)
	}
	if _, err := f.WriteString("#!/bin/sh\n" + script); err != nil {
		_ = f.Close()
		t.Fatalf("write fake CLI: %v", err)
	}
	if err := f.Chmod(0o700); err != nil {
		_ = f.Close()
		t.Fatalf("chmod fake CLI: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close fake CLI: %v", err)
	}
	return path
}

type contractCLISpec struct {
	stdoutFixture string
	stderrFixture string
	responseText  string
	exitCode      int
}

func newContractCLICommand(t *testing.T, spec contractCLISpec) (Command, string) {
	t.Helper()
	dir := t.TempDir()
	stdoutPath := filepath.Join(dir, "stdout.txt")
	stderrPath := filepath.Join(dir, "stderr.txt")
	respPath := filepath.Join(dir, "response.txt")
	argsPath := filepath.Join(dir, "args.txt")
	stdinPath := filepath.Join(dir, "stdin.txt")

	var stdoutData, stderrData string
	if spec.stdoutFixture != "" {
		stdoutData = readContractFixture(t, spec.stdoutFixture)
	}
	if spec.stderrFixture != "" {
		stderrData = readContractFixture(t, spec.stderrFixture)
	}
	for path, content := range map[string]string{
		stdoutPath: stdoutData,
		stderrPath: stderrData,
		respPath:   spec.responseText,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}

	script := `set -eu
printf '%s\n' "$@" > "$FAKE_ARGS_FILE"
cat > "$FAKE_STDIN_FILE"
out_file=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "-o" ] && [ "$#" -gt 1 ]; then
    out_file="$2"
    shift 2
    continue
  fi
  shift
done
if [ -n "$out_file" ] && [ -s "$FAKE_RESPONSE_FILE" ]; then
  cat "$FAKE_RESPONSE_FILE" > "$out_file"
fi
cat "$FAKE_STDOUT_FILE"
cat "$FAKE_STDERR_FILE" >&2
exit "$FAKE_EXIT_CODE"
`
	bin := writeFakeCLI(t, script)
	cmd := Command{
		Path: bin,
		Env: []string{
			"PATH=/usr/bin:/bin",
			"FAKE_ARGS_FILE=" + argsPath,
			"FAKE_STDIN_FILE=" + stdinPath,
			"FAKE_STDOUT_FILE=" + stdoutPath,
			"FAKE_STDERR_FILE=" + stderrPath,
			"FAKE_RESPONSE_FILE=" + respPath,
			"FAKE_EXIT_CODE=" + strconv.Itoa(spec.exitCode),
		},
	}
	return cmd, dir
}

func readLinesFile(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	trimmed := strings.TrimSuffix(string(data), "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func TestClaudeAdapterContract(t *testing.T) {
	t.Run("decodeEnvelope and approvedUsageModel against fixtures", func(t *testing.T) {
		successRaw := readContractFixture(t, "claude_envelope_success.json")
		env, res := decodeEnvelope(proc.Result{Stdout: successRaw}, Result{})
		if res.Error != nil {
			t.Fatalf("decodeEnvelope(success) error = %v", res.Error)
		}
		if res.SessionID != "sess-claude-contract-001" {
			t.Errorf("SessionID = %q, want sess-claude-contract-001", res.SessionID)
		}
		if res.CostUSD == nil || *res.CostUSD != 0.0185 {
			t.Errorf("CostUSD = %v, want 0.0185", res.CostUSD)
		}
		if res.TokensUsed != 2750 {
			t.Errorf("TokensUsed = %d, want 2750", res.TokensUsed)
		}
		if res.TokenUsage == nil || res.TokenUsage.CacheReadTokens != 800 || res.TokenUsage.CacheCreationTokens != 300 {
			t.Errorf("TokenUsage = %+v, want cache read=800 creation=300", res.TokenUsage)
		}
		claude := Claude{}
		for used := range env.ModelUsage {
			if !claude.approvedUsageModel(used) {
				t.Errorf("approvedUsageModel(%q) = false, want true", used)
			}
		}

		quotaRaw := readContractFixture(t, "claude_envelope_quota.json")
		_, quotaRes := decodeEnvelope(proc.Result{Stdout: quotaRaw}, Result{ReturnCode: 1})
		if quotaRes.Error == nil || quotaRes.Error.Class != quota.QuotaExhausted {
			t.Fatalf("decodeEnvelope(quota) = %+v, want %s", quotaRes, quota.QuotaExhausted)
		}
	})

	t.Run("Claude.Execute end-to-end contract", func(t *testing.T) {
		sevenDayReset := time.Unix(1792900000, 0).UTC()
		for _, tc := range []struct {
			name           string
			spec           contractCLISpec
			model          string
			wantErrClass   quota.ErrorClass
			wantSessionID  string
			wantTokens     int
			wantCost       float64
			wantWindows    map[string]quota.Window
			wantStructured map[string]any
		}{
			{
				name:          "success envelope with dated claude-* modelUsage",
				spec:          contractCLISpec{stdoutFixture: "claude_envelope_success.json"},
				model:         "claude-sonnet-4-6",
				wantSessionID: "sess-claude-contract-001",
				wantTokens:    2750,
				wantCost:      0.0185,
			},
			{
				name:          "stream-json success with structured output",
				spec:          contractCLISpec{stdoutFixture: "claude_stream_success.jsonl"},
				model:         "claude-sonnet-4-6",
				wantSessionID: "sess-claude-stream-003",
				wantTokens:    2750,
				wantCost:      0.0185,
				wantWindows: map[string]quota.Window{
					"five_hour": {Utilization: 0.6, ResetsAt: time.Unix(1792800000, 0).UTC(), Status: "allowed"},
					"seven_day": {Utilization: 0.82, ResetsAt: sevenDayReset, Status: "allowed_warning"},
				},
				wantStructured: map[string]any{"summary": "All checks passed."},
			},
			{
				name:          "quota error envelope",
				spec:          contractCLISpec{stdoutFixture: "claude_envelope_quota.json", exitCode: 1},
				model:         "sonnet",
				wantErrClass:  quota.QuotaExhausted,
				wantSessionID: "sess-claude-quota-002",
			},
			{
				name:          "stream-json quota error retains usage and windows",
				spec:          contractCLISpec{stdoutFixture: "claude_stream_quota.jsonl", exitCode: 1},
				model:         "claude-sonnet-4-6",
				wantErrClass:  quota.QuotaExhausted,
				wantSessionID: "sess-claude-stream-004",
				wantTokens:    200,
				wantCost:      0.002,
				wantWindows: map[string]quota.Window{
					"seven_day": {Utilization: 1, ResetsAt: sevenDayReset, Status: "rejected"},
				},
			},
			{
				name:         "auth error stderr",
				spec:         contractCLISpec{stderrFixture: "claude_stderr_auth.txt", exitCode: 1},
				model:        "sonnet",
				wantErrClass: quota.AuthOrBinaryError,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd, dir := newContractCLICommand(t, tc.spec)
				res := (Claude{Command: cmd}).Execute(context.Background(), Request{
					Prompt: "Review the contract.",
					Model:  tc.model,
				})
				args := readLinesFile(t, filepath.Join(dir, "args.txt"))
				if !slices.Contains(args, "-p") || !argsContainSeq(args, "--output-format", "stream-json") || !slices.Contains(args, "--verbose") {
					t.Errorf("claude args = %v; want -p, --output-format stream-json, and --verbose", args)
				}
				if len(args) < 7 || args[3] != "--model" || args[5] != "--disable-slash-commands" || args[6] != "--setting-sources" {
					t.Errorf("claude args = %v; want --model, its value, --disable-slash-commands, and --setting-sources at positions 4–7", args)
				}
				if tc.wantErrClass != "" {
					if res.Error == nil || res.Error.Class != tc.wantErrClass {
						t.Fatalf("Execute() error = %v, want class %s", res.Error, tc.wantErrClass)
					}
				} else if res.Error != nil || res.ReturnCode != 0 {
					t.Fatalf("Execute() = %+v, want success", res)
				}
				if res.SessionID != tc.wantSessionID {
					t.Errorf("SessionID = %q, want %q", res.SessionID, tc.wantSessionID)
				}
				if res.TokensUsed != tc.wantTokens {
					t.Errorf("TokensUsed = %d, want %d", res.TokensUsed, tc.wantTokens)
				}
				if tc.wantCost != 0 && (res.CostUSD == nil || *res.CostUSD != tc.wantCost) {
					t.Errorf("CostUSD = %v, want %v", res.CostUSD, tc.wantCost)
				}
				if !reflect.DeepEqual(res.RateLimitWindows, tc.wantWindows) {
					t.Errorf("RateLimitWindows = %+v, want %+v", res.RateLimitWindows, tc.wantWindows)
				}
				if tc.wantStructured != nil && !reflect.DeepEqual(res.StructuredOutput, tc.wantStructured) {
					t.Errorf("StructuredOutput = %+v, want %+v", res.StructuredOutput, tc.wantStructured)
				}
				if tc.wantErrClass != "" {
					return
				}
				if _, ok := res.ModelUsage["claude-sonnet-4-6-20250514"]; !ok {
					t.Errorf("ModelUsage = %+v, want claude-sonnet-4-6-20250514", res.ModelUsage)
				}
				if res.TokenUsage == nil || res.TokenUsage.InputTokens != 1200 || res.TokenUsage.OutputTokens != 450 {
					t.Errorf("TokenUsage = %+v, want input=1200 output=450", res.TokenUsage)
				}
			})
		}
	})
}

func TestCodexAdapterContract(t *testing.T) {
	t.Run("parseCodexStdout and stderr fallback parsers", func(t *testing.T) {
		stdoutRaw := readContractFixture(t, "codex_stdout_success.jsonl")
		parsed := parseCodexStdout(stdoutRaw)
		if !parsed.found || parsed.errorText != "" {
			t.Fatalf("parseCodexStdout = %+v, want found=true and empty errorText", parsed)
		}
		if parsed.session != "0194f1c2-3a4b-7c8d-9e0f-codex0000001" {
			t.Errorf("session = %q, want 0194f1c2-3a4b-7c8d-9e0f-codex0000001", parsed.session)
		}
		wantStdoutUsage := &TokenUsage{
			InputTokens:     1500,
			CacheReadTokens: 500,
			OutputTokens:    320,
			ThinkingTokens:  90,
			TotalTokens:     1820,
		}
		if !reflect.DeepEqual(parsed.usage, wantStdoutUsage) {
			t.Errorf("usage = %+v, want %+v", parsed.usage, wantStdoutUsage)
		}

		stderrUsageRaw := readContractFixture(t, "codex_stderr_usage.txt")
		sess, tokens := ParseCodexStderr(stderrUsageRaw)
		if sess != "0194f1c2-3a4b-7c8d-9e0f-codex0000002" || tokens != 1550 {
			t.Errorf("ParseCodexStderr = (%q, %d), want (0194f1c2-3a4b-7c8d-9e0f-codex0000002, 1550)", sess, tokens)
		}
		wantStderrUsage := &TokenUsage{
			InputTokens:     1200,
			CacheReadTokens: 400,
			OutputTokens:    350,
			ThinkingTokens:  80,
			TotalTokens:     1550,
		}
		if got := ParseCodexTokenUsage(stderrUsageRaw); !reflect.DeepEqual(got, wantStderrUsage) {
			t.Errorf("ParseCodexTokenUsage = %+v, want %+v", got, wantStderrUsage)
		}
	})

	t.Run("Codex.Execute end-to-end contract", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			spec          contractCLISpec
			wantErrClass  quota.ErrorClass
			wantSessionID string
			wantTokens    int
			wantResponse  string
		}{
			{
				name: "jsonl stdout with -o response file",
				spec: contractCLISpec{
					stdoutFixture: "codex_stdout_success.jsonl",
					responseText:  "Final codex response text.",
				},
				wantSessionID: "0194f1c2-3a4b-7c8d-9e0f-codex0000001",
				wantTokens:    1820,
				wantResponse:  "Final codex response text.",
			},
			{
				name: "stderr usage fallback with -o response file",
				spec: contractCLISpec{
					stderrFixture: "codex_stderr_usage.txt",
					responseText:  "Fallback codex response.",
				},
				wantSessionID: "0194f1c2-3a4b-7c8d-9e0f-codex0000002",
				wantTokens:    1550,
				wantResponse:  "Fallback codex response.",
			},
			{
				name: "quota stderr classification",
				spec: contractCLISpec{
					stderrFixture: "codex_stderr_quota.txt",
					exitCode:      1,
				},
				wantErrClass: quota.QuotaExhausted,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd, dir := newContractCLICommand(t, tc.spec)
				res := (Codex{Command: cmd}).Execute(context.Background(), Request{
					Prompt: "Check codex contract.",
					Model:  "gpt-6.2-sol",
				})
				args := readLinesFile(t, filepath.Join(dir, "args.txt"))
				if len(args) == 0 || args[0] != "exec" || !slices.Contains(args, "--json") || !slices.Contains(args, "-o") {
					t.Errorf("codex args = %v; want exec ... --json ... -o", args)
				}
				if tc.wantErrClass != "" {
					if res.Error == nil || res.Error.Class != tc.wantErrClass {
						t.Fatalf("Execute() error = %v, want class %s", res.Error, tc.wantErrClass)
					}
					return
				}
				if res.Error != nil || res.ReturnCode != 0 {
					t.Fatalf("Execute() = %+v, want success", res)
				}
				if res.Response != tc.wantResponse {
					t.Errorf("Response = %q, want %q", res.Response, tc.wantResponse)
				}
				if res.SessionID != tc.wantSessionID {
					t.Errorf("SessionID = %q, want %q", res.SessionID, tc.wantSessionID)
				}
				if res.TokensUsed != tc.wantTokens {
					t.Errorf("TokensUsed = %d, want %d", res.TokensUsed, tc.wantTokens)
				}
			})
		}
	})
}

func TestAGYAdapterContract(t *testing.T) {
	t.Run("decodeEnvelope and agyStreamResult against fixtures", func(t *testing.T) {
		jsonRaw := readContractFixture(t, "agy_json_success.json")
		_, jsonRes := decodeEnvelope(proc.Result{Stdout: jsonRaw}, Result{})
		if jsonRes.Error != nil || jsonRes.SessionID != "conv-agy-contract-001" || jsonRes.TokensUsed != 310 {
			t.Fatalf("decodeEnvelope(agy json) = %+v", jsonRes)
		}
		if jsonRes.TokenUsage == nil || jsonRes.TokenUsage.ThinkingTokens != 40 || jsonRes.TokenUsage.CacheReadTokens != 60 {
			t.Errorf("TokenUsage = %+v, want thinking=40 cache_read=60", jsonRes.TokenUsage)
		}

		streamRaw := readContractFixture(t, "agy_stream_success.jsonl")
		extracted := agyStreamResult(streamRaw)
		if extracted == "" {
			t.Fatal("agyStreamResult(success) returned empty string")
		}
		_, streamRes := decodeEnvelope(proc.Result{Stdout: extracted}, Result{})
		if streamRes.Error != nil || streamRes.SessionID != "conv-agy-stream-002" || streamRes.TokensUsed != 4200 {
			t.Fatalf("decodeEnvelope(agy stream) = %+v", streamRes)
		}

		quotaRaw := readContractFixture(t, "agy_stream_quota.jsonl")
		quotaExtracted := agyStreamResult(quotaRaw)
		_, quotaRes := decodeEnvelope(proc.Result{Stdout: quotaExtracted}, Result{ReturnCode: 1})
		if quotaRes.Error == nil || quotaRes.Error.Class != quota.QuotaExhausted {
			t.Fatalf("decodeEnvelope(agy stream quota) = %+v, want %s", quotaRes, quota.QuotaExhausted)
		}
	})

	t.Run("AGY.Execute normal and streaming contracts", func(t *testing.T) {
		largePrompt := strings.Repeat("a", agyArgumentLimit+128)
		for _, tc := range []struct {
			name          string
			prompt        string
			spec          contractCLISpec
			wantStreaming bool
			wantErrClass  quota.ErrorClass
			wantSessionID string
			wantTokens    int
			wantResponse  string
		}{
			{
				name:          "normal prompt uses json format",
				prompt:        "Summarize the diff.",
				spec:          contractCLISpec{stdoutFixture: "agy_json_success.json"},
				wantSessionID: "conv-agy-contract-001",
				wantTokens:    310,
				wantResponse:  "Reviewed the diff and found no actionable issues.",
			},
			{
				name:          "over-64KiB prompt uses stream-json",
				prompt:        largePrompt,
				spec:          contractCLISpec{stdoutFixture: "agy_stream_success.jsonl"},
				wantStreaming: true,
				wantSessionID: "conv-agy-stream-002",
				wantTokens:    4200,
				wantResponse:  "Large prompt analysis complete.",
			},
			{
				name:          "stream-json quota envelope",
				prompt:        largePrompt,
				spec:          contractCLISpec{stdoutFixture: "agy_stream_quota.jsonl", exitCode: 1},
				wantStreaming: true,
				wantErrClass:  quota.QuotaExhausted,
			},
			{
				name:         "stderr auth error",
				prompt:       "Check auth error.",
				spec:         contractCLISpec{stderrFixture: "agy_stderr_error.txt", exitCode: 1},
				wantErrClass: quota.AuthOrBinaryError,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd, dir := newContractCLICommand(t, tc.spec)
				res := (AGY{Command: cmd}).Execute(context.Background(), Request{
					Prompt: tc.prompt,
					Model:  "gemini-4-hydrogen-medium",
				})
				args := readLinesFile(t, filepath.Join(dir, "args.txt"))
				if tc.wantStreaming {
					if !argsContainSeq(args, "--output-format", "stream-json") || !argsContainSeq(args, "--input-format", "stream-json") {
						t.Errorf("agy streaming args = %v; want stream-json flags", args)
					}
					stdinBytes, err := os.ReadFile(filepath.Join(dir, "stdin.txt"))
					if err != nil {
						t.Fatalf("read stdin.txt: %v", err)
					}
					var msg struct {
						Event   string `json:"event"`
						Message struct {
							Content []struct {
								Type string `json:"type"`
								Text string `json:"text"`
							} `json:"content"`
						} `json:"message"`
					}
					if err := json.Unmarshal(stdinBytes, &msg); err != nil {
						t.Fatalf("unmarshal agy stream stdin: %v", err)
					}
					if msg.Event != "user" || len(msg.Message.Content) != 1 || msg.Message.Content[0].Text != tc.prompt {
						t.Errorf("stream stdin event = %q, blocks = %d; want user prompt", msg.Event, len(msg.Message.Content))
					}
				} else if !argsContainSeq(args, "--output-format", "json") {
					t.Errorf("agy normal args = %v; want --output-format json", args)
				}

				if tc.wantErrClass != "" {
					if res.Error == nil || res.Error.Class != tc.wantErrClass {
						t.Fatalf("Execute() error = %v, want class %s", res.Error, tc.wantErrClass)
					}
					return
				}
				if res.Error != nil || res.ReturnCode != 0 {
					t.Fatalf("Execute() = %+v, want success", res)
				}
				if res.SessionID != tc.wantSessionID {
					t.Errorf("SessionID = %q, want %q", res.SessionID, tc.wantSessionID)
				}
				if res.TokensUsed != tc.wantTokens {
					t.Errorf("TokensUsed = %d, want %d", res.TokensUsed, tc.wantTokens)
				}
				if res.Response != tc.wantResponse {
					t.Errorf("Response = %q, want %q", res.Response, tc.wantResponse)
				}
			})
		}
	})
}
