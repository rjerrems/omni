package verify

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name        string
		input, want []string
	}{
		{"allowlist", []string{"PATH=/bin", "HOME=/tmp", "LANG=C", "GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "CARGO_HOME=/tmp", "RUSTUP_HOME=/tmp", "NODE_ENV=test", "NPM_CONFIG_CACHE=/tmp", "PYTHONPATH=/tmp", "VIRTUAL_ENV=/tmp", "LC_ALL=C", "LD_PRELOAD=evil", "BASH_ENV=evil", "CI=0", "TERM=x"}, []string{"PATH=/bin", "HOME=/tmp", "LANG=C", "GOFLAGS=-mod=readonly", "CGO_ENABLED=0", "CARGO_HOME=/tmp", "RUSTUP_HOME=/tmp", "NODE_ENV=test", "NPM_CONFIG_CACHE=/tmp", "PYTHONPATH=/tmp", "VIRTUAL_ENV=/tmp", "LC_ALL=C"}},
		{"flutter dart", []string{"PUB_CACHE=/p", "FLUTTER_ROOT=/f", "DART_SDK=/d", "FLUTTER_TOKEN=x", "DART_SECRET=x"}, []string{"PUB_CACHE=/p", "FLUTTER_ROOT=/f", "DART_SDK=/d"}},
		{"secret precedence", []string{"GOOGLE_APPLICATION_CREDENTIALS=x", "GO_TOKEN=x", "NPM_KEY=x", "CARGO_SECRET=x", "AWS_REGION=x", "ANTHROPIC_MODEL=x", "OPENAI_BASE_URL=x", "NODE_token=x", "UNRELATED=x"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			want := append(tc.want, "CI=1", "NO_COLOR=1", "TERM=dumb")
			if got := Environment(tc.input); !reflect.DeepEqual(got, want) {
				t.Fatalf("got %v, want %v", got, want)
			}
		})
	}
}
func TestRun(t *testing.T) {
	for _, tc := range []struct {
		name, command string
		code          int
		output        string
	}{
		{"stdin eof", "read value; printf '%s' eof", 0, "eof"},
		{"success", "printf '%s' \"$CI:$NO_COLOR:$TERM\"", 0, "1:1:dumb"},
		{"failure", "printf diagnostic >&2; exit 7", 7, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Run(context.Background(), t.TempDir(), tc.command)
			if got.ReturnCode != tc.code || got.Stdout != tc.output || (err != nil) != (tc.code != 0) {
				t.Fatalf("got %+v, %v; want code %d stdout %q", got, err, tc.code, tc.output)
			}
			if err != nil {
				var typed *Error
				var exitErr *exec.ExitError
				if !errors.As(err, &typed) || !errors.As(err, &exitErr) {
					t.Fatalf("got %v, want wrapped exit error", err)
				}
			}
		})
	}
}
func TestTailCapture(t *testing.T) {
	for _, tc := range []struct{ name, redirect string }{{"stdout", ""}, {"stderr", " >&2"}} {
		t.Run(tc.name, func(t *testing.T) {
			command := "{ head -c 200000 /dev/zero | tr '\\000' x; printf tail; }" + tc.redirect
			got, err := Run(context.Background(), t.TempDir(), command)
			if err != nil {
				t.Fatal(err)
			}
			output := got.Stdout
			if tc.redirect != "" {
				output = got.Stderr
			}
			if len(output) != OutputLimit || !strings.HasSuffix(output, "tail") {
				t.Fatalf("got length %d, want %d and tail suffix", len(output), OutputLimit)
			}
		})
	}
}
func TestCancellation(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deadline bool
		code     int
	}{{"cancel", false, 130}, {"deadline", true, 124}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if tc.deadline {
				var stop context.CancelFunc
				ctx, stop = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
				defer stop()
			}
			got, err := Run(ctx, t.TempDir(), "sleep 60")
			if got.ReturnCode != tc.code || err == nil {
				t.Fatalf("got %+v, %v; want code %d", got, err, tc.code)
			}
		})
	}
}

func TestFormatForPrompt(t *testing.T) {
	large := "HEAD_START\n" + strings.Repeat("x", promptStreamLimit+2048) + "\nTAIL_END"
	for _, tc := range []struct {
		name                 string
		results              []Result
		includeFailureOutput bool
		wantEmpty            bool
		wantContains         []string
		wantOmits            []string
	}{
		{
			name:      "empty results",
			results:   nil,
			wantEmpty: true,
		},
		{
			name: "passing result omits stdout and stderr and duration",
			results: []Result{
				{Command: "go test ./...", ReturnCode: 0, Stdout: "ok all", Stderr: "warn", DurationSeconds: 1.234},
			},
			includeFailureOutput: true,
			wantContains:         []string{"go test ./...", "returncode: 0"},
			wantOmits:            []string{"ok all", "warn", "1.234", "duration_s"},
		},
		{
			name: "failing result with includeFailureOutput false omits output",
			results: []Result{
				{Command: "go vet ./...", ReturnCode: 2, Stdout: "vet out", Stderr: "vet err", DurationSeconds: 0.987},
			},
			includeFailureOutput: false,
			wantContains:         []string{"go vet ./...", "returncode: 2"},
			wantOmits:            []string{"vet out", "vet err", "0.987", "duration_s"},
		},
		{
			name: "failing result with includeFailureOutput true includes bounded head+tail",
			results: []Result{
				{Command: "go test ./pkg", ReturnCode: 1, Stdout: large, Stderr: "boom", DurationSeconds: 3.1415},
			},
			includeFailureOutput: true,
			wantContains:         []string{"go test ./pkg", "returncode: 1", "HEAD_START", "TAIL_END", "...[truncated ", "boom"},
			wantOmits:            []string{"3.1415", "duration_s"},
		},
		{
			name: "failing result with invalid utf8 preserves surrounding ascii diagnostics",
			results: []Result{
				{
					Command:         "go test ./badutf8",
					ReturnCode:      1,
					Stdout:          "\xffHEAD_DIAGNOSTIC\n" + strings.Repeat("a", promptStreamLimit+512) + "\nTAIL_DIAGNOSTIC\xfe",
					Stderr:          "\x80STDERR_HEAD\n" + strings.Repeat("b", promptStreamLimit+512) + "\nSTDERR_TAIL\xff",
					DurationSeconds: 2.718,
				},
			},
			includeFailureOutput: true,
			wantContains:         []string{"HEAD_DIAGNOSTIC", "TAIL_DIAGNOSTIC", "STDERR_HEAD", "STDERR_TAIL", "...[truncated "},
			wantOmits:            []string{"2.718", "duration_s"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatForPrompt(tc.results, tc.includeFailureOutput)
			if !utf8.ValidString(got) {
				t.Fatalf("FormatForPrompt output is not valid UTF-8: %q", got)
			}
			if tc.wantEmpty {
				if got != "" {
					t.Fatalf("got %q, want empty", got)
				}
				return
			}
			for _, want := range tc.wantContains {
				if !strings.Contains(got, want) {
					t.Fatalf("expected %q in output:\n%s", want, got)
				}
			}
			for _, omit := range tc.wantOmits {
				if strings.Contains(got, omit) {
					t.Fatalf("did not expect %q in output:\n%s", omit, got)
				}
			}
		})
	}
}

func TestFormatForCritic(t *testing.T) {
	const passingStatus = "- `check` -> returncode: 0\n"
	large := "HEAD\n" + strings.Repeat("界", 600)
	wantTail := "...[truncated 278 bytes]...\n" + strings.Repeat("界", 509)
	failure := []Result{{Command: "fail", ReturnCode: 2, Stdout: "HEAD\n" + strings.Repeat("x", 12*1024) + "\nTAIL", Stderr: "diagnostic"}}
	for _, tc := range []struct {
		name    string
		results []Result
		want    string
	}{
		{name: "no results"},
		{
			name:    "passing streams",
			results: []Result{{Command: "check", Stdout: "ok pkg (cached)\n", Stderr: "warning", DurationSeconds: 1.25}},
			want:    passingStatus + "  stdout:\nok pkg (cached)\n  stderr:\nwarning\n",
		},
		{
			name:    "long passing streams cut at rune boundaries",
			results: []Result{{Command: "check", Stdout: large + "(cached)", Stderr: large + "passed!\n"}},
			want:    passingStatus + "  stdout:\n" + wantTail + "(cached)\n  stderr:\n" + wantTail + "passed!\n",
		},
		{
			name:    "empty passing streams are omitted",
			results: []Result{{Command: "check"}},
			want:    passingStatus,
		},
		{
			name:    "invalid utf8 in passing output is replaced",
			results: []Result{{Command: "check", Stderr: "warn\xffing"}},
			want:    passingStatus + "  stderr:\nwarn\ufffding\n",
		},
		{
			name:    "failed command retains existing head and tail diagnostics",
			results: append([]Result{{Command: "check"}}, failure...),
			want:    passingStatus + FormatForPrompt(failure, true),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := FormatForCritic(tc.results)
			if !utf8.ValidString(got) {
				t.Fatalf("FormatForCritic output is not valid UTF-8: %q", got)
			}
			if got != tc.want {
				t.Errorf("FormatForCritic() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFormatReplacesNUL(t *testing.T) {
	const stdout, cleanStdout = "out.go\x00", "out.go�"
	const stderr, cleanStderr = "err.go\x00", "err.go�"
	const head, cleanHead = "head.go\x00", "head.go�"
	const tail, cleanTail = "tail.go\x00", "tail.go�"
	passing := []Result{{Command: "check", Stdout: stdout, Stderr: stderr}}
	failing := []Result{{Command: "check", ReturnCode: 1, Stdout: stdout, Stderr: stderr}}
	truncated := []Result{{Command: "check", ReturnCode: 1, Stdout: head + strings.Repeat("x", promptStreamLimit) + tail}}
	prompt := func(r []Result) string { return FormatForPrompt(r, true) }
	for _, tc := range []struct {
		name    string
		format  func([]Result) string
		results []Result
		want    []string
	}{
		{"passing critic", FormatForCritic, passing, []string{cleanStdout, cleanStderr}},
		{"failing prompt", prompt, failing, []string{cleanStdout, cleanStderr}},
		{"failing critic", FormatForCritic, failing, []string{cleanStdout, cleanStderr}},
		{"truncated failing prompt", prompt, truncated, []string{cleanHead, cleanTail, "...[truncated "}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.format(tc.results)
			if strings.ContainsRune(got, 0) {
				t.Fatalf("NUL not replaced: %q", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("missing %q in %q", want, got)
				}
			}
		})
	}
}

func TestFormatBoundsNULHeavyFailingStream(t *testing.T) {
	results := []Result{{Command: "check", ReturnCode: 1, Stdout: strings.Repeat("\x00", promptStreamLimit+2048)}}
	got := FormatForPrompt(results, true)
	if strings.ContainsRune(got, 0) {
		t.Fatal("NUL not replaced")
	}
	const header = "- `check` -> returncode: 1\n  stdout:\n"
	body, ok := strings.CutPrefix(got, header)
	if !ok {
		t.Fatalf("missing header: %q", got)
	}
	// truncateHeadTail counts its notice within the limit; the formatter adds a final newline.
	body = strings.TrimSuffix(body, "\n")
	if len(body) > promptStreamLimit {
		t.Fatalf("stream is %d bytes, limit %d", len(body), promptStreamLimit)
	}
}

func TestTruncateHeadTailDigitBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		limit int
	}{
		{
			name:  "one byte over promptStreamLimit",
			input: strings.Repeat("a", promptStreamLimit+1),
			limit: promptStreamLimit,
		},
		{
			name:  "two-to-three digit marker boundary",
			input: strings.Repeat("b", promptStreamLimit+99),
			limit: promptStreamLimit,
		},
		{
			name:  "three-to-four digit marker boundary",
			input: strings.Repeat("c", promptStreamLimit+999),
			limit: promptStreamLimit,
		},
		{
			name:  "multibyte utf8 over promptStreamLimit",
			input: strings.Repeat("é", (promptStreamLimit/2)+50),
			limit: promptStreamLimit,
		},
		{
			name:  "small limit fallback preserves utf8",
			input: strings.Repeat("🚀", 10),
			limit: 9,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := truncateHeadTail(tc.input, tc.limit)
			if len(got) > tc.limit {
				t.Fatalf("len(got) = %d > limit %d", len(got), tc.limit)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("output is not valid UTF-8: %q", got)
			}
			const prefix = "\n...[truncated "
			const suffix = " bytes]...\n"
			if idx := strings.Index(got, prefix); idx != -1 {
				rest := got[idx+len(prefix):]
				end := strings.Index(rest, suffix)
				if end == -1 {
					t.Fatalf("malformed marker in %q", got)
				}
				omitted, err := strconv.Atoi(rest[:end])
				if err != nil {
					t.Fatalf("parse omitted count: %v", err)
				}
				markerLen := len(prefix) + end + len(suffix)
				retained := len(got) - markerLen
				wantOmitted := len(tc.input) - retained
				if omitted != wantOmitted {
					t.Fatalf("marker omitted = %d, want %d (len(input)=%d, retained=%d)", omitted, wantOmitted, len(tc.input), retained)
				}
				if got[:idx] != tc.input[:idx] {
					t.Fatalf("head mismatch")
				}
				tail := got[idx+markerLen:]
				if tail != tc.input[len(tc.input)-len(tail):] {
					t.Fatalf("tail mismatch")
				}
			} else if tc.limit > len(fmt.Sprintf("\n...[truncated %d bytes]...\n", len(tc.input))) {
				t.Fatalf("expected truncation marker for limit %d", tc.limit)
			}
		})
	}
}
