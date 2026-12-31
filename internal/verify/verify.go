// Package verify executes deterministic checks with bounded diagnostic output.
package verify

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/rjerrems/omni/internal/proc"
)

// OutputLimit caps the number of bytes retained from each of stdout and stderr
// when running a verification command.
const OutputLimit = 64 * 1024

// Error wraps an execution or validation failure from a verification command.
type Error struct{ Err error }

// Error returns the prefixed error message.
func (e *Error) Error() string { return "verify: " + e.Err.Error() }

// Unwrap returns the underlying error.
func (e *Error) Unwrap() error { return e.Err }

// Result holds the outcome and bounded output streams of a verification command.
type Result struct {
	Command         string  `json:"command"`
	ReturnCode      int     `json:"returncode"`
	Stdout          string  `json:"stdout"`
	Stderr          string  `json:"stderr"`
	DurationSeconds float64 `json:"duration_s"`
}

// Environment filters env to safe build and runtime variables, strips
// credential-bearing keys, and appends non-interactive CI defaults.
func Environment(env []string) []string {
	clean := []string{}
	for _, item := range env {
		key, _, ok := strings.Cut(item, "=")
		if !ok {
			continue
		}
		upper := strings.ToUpper(key)
		forbidden := false
		for _, suffix := range []string{"_TOKEN", "_KEY", "_SECRET"} {
			forbidden = forbidden || strings.HasSuffix(upper, suffix)
		}
		for _, prefix := range []string{"ANTHROPIC_", "OPENAI_", "AWS_", "GOOGLE_"} {
			forbidden = forbidden || strings.HasPrefix(upper, prefix)
		}
		if forbidden {
			continue
		}
		allowed := false
		switch key {
		case "PATH", "HOME", "USER", "LOGNAME", "SHELL", "TMPDIR", "LANG", "PYTHONPATH", "VIRTUAL_ENV", "PUB_CACHE", "FLUTTER_ROOT", "DART_SDK":
			allowed = true
		}
		for _, prefix := range []string{"LC_", "GO", "CGO_", "CARGO_", "RUSTUP_", "NODE_", "NPM_"} {
			allowed = allowed || strings.HasPrefix(key, prefix)
		}
		if allowed {
			clean = append(clean, item)
		}
	}
	return append(clean, "CI=1", "NO_COLOR=1", "TERM=dumb")
}

// Run executes command via /bin/sh -c in dir with a sanitized environment and
// bounded output, returning any failure wrapped in *Error.
func Run(ctx context.Context, dir, command string) (Result, error) {
	if strings.TrimSpace(command) == "" {
		return Result{}, &Error{fmt.Errorf("command is required")}
	}
	output, err := proc.Run(ctx, proc.Spec{Path: "/bin/sh", Args: []string{"-c", command}, Dir: dir, Env: Environment(os.Environ()), NullStdin: true, Grace: 5 * time.Second, OutputLimit: OutputLimit})
	result := Result{Command: command, ReturnCode: output.ReturnCode, Stdout: output.Stdout, Stderr: output.Stderr, DurationSeconds: output.Duration.Seconds()}
	if err != nil {
		return result, &Error{err}
	}
	return result, nil
}

const (
	promptStreamLimit      = 12 * 1024
	passingTailStreamLimit = 1536
)

// FormatForPrompt formats verification results deterministically for LLM prompts,
// omitting volatile durations and passing-command output.
func FormatForPrompt(results []Result, includeFailureOutput bool) string {
	return formatResults(results, false, includeFailureOutput)
}

// FormatForCritic includes short tails from passing commands as-is (so they may
// contain volatile content such as test durations) and bounded head-and-tail
// diagnostics from failing commands. For truncated passing streams, the omitted
// byte count is measured after invalid UTF-8 and NUL replacement.
func FormatForCritic(results []Result) string {
	return formatResults(results, true, true)
}

func formatResults(results []Result, includePassingOutput, includeFailureOutput bool) string {
	var b strings.Builder
	for _, r := range results {
		fmt.Fprintf(&b, "- `%s` -> returncode: %d\n", r.Command, r.ReturnCode)
		passing := r.ReturnCode == 0
		if (passing && !includePassingOutput) || (!passing && !includeFailureOutput) {
			continue
		}
		for _, stream := range []struct{ name, output string }{{"stdout", r.Stdout}, {"stderr", r.Stderr}} {
			if stream.output == "" {
				continue
			}
			fmt.Fprintf(&b, "  %s:\n", stream.name)
			if passing {
				output := strings.ReplaceAll(strings.ToValidUTF8(stream.output, "\ufffd"), "\x00", "\ufffd")
				tail := trimTailString(output, passingTailStreamLimit)
				if omitted := len(output) - len(tail); omitted > 0 {
					fmt.Fprintf(&b, "...[truncated %d bytes]...\n", omitted)
				}
				b.WriteString(tail)
			} else {
				// NUL cannot appear in a CLI argument (EINVAL).
				b.WriteString(truncateHeadTail(strings.ReplaceAll(stream.output, "\x00", "�"), promptStreamLimit))
			}
			if !strings.HasSuffix(stream.output, "\n") {
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

func truncateHeadTail(s string, limit int) string {
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "\ufffd")
	}
	if limit <= 0 || len(s) <= limit {
		return s
	}
	omitted := len(s) - limit
	for {
		marker := fmt.Sprintf("\n...[truncated %d bytes]...\n", omitted)
		avail := limit - len(marker)
		if avail <= 0 {
			return trimHeadString(s, limit)
		}
		headBudget := avail / 4
		tailBudget := avail - headBudget
		head := trimHeadString(s, headBudget)
		tail := trimTailString(s, tailBudget)
		newOmitted := len(s) - len(head) - len(tail)
		finalMarker := fmt.Sprintf("\n...[truncated %d bytes]...\n", newOmitted)
		if len(head)+len(finalMarker)+len(tail) <= limit {
			return head + finalMarker + tail
		}
		omitted = newOmitted
	}
}

func trimHeadString(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) > maxBytes {
		s = s[:maxBytes]
	}
	for i := 0; i < utf8.UTFMax && len(s) > 0; i++ {
		r, size := utf8.DecodeLastRuneInString(s)
		if r != utf8.RuneError || size != 1 {
			break
		}
		if s[len(s)-1]&0xC0 == 0x80 {
			s = s[:len(s)-1]
			continue
		}
		if s[len(s)-1]&0xC0 == 0xC0 {
			s = s[:len(s)-1]
		}
		break
	}
	return s
}

func trimTailString(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) > maxBytes {
		s = s[len(s)-maxBytes:]
	}
	for i := 0; i < utf8.UTFMax-1 && len(s) > 0 && (s[0]&0xC0 == 0x80); i++ {
		s = s[1:]
	}
	return s
}
