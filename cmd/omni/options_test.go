package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/runner"
)

func TestInterspersed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		model  string
		json   bool
		prompt []string
	}{
		{"flags after prompt", []string{"hello", "world", "-m", "opus", "--json"}, "opus", true, []string{"hello", "world"}},
		{"equals", []string{"hello", "--model=opus", "--json=false"}, "opus", false, []string{"hello"}},
		{"sentinel", []string{"hello", "--", "--json", "-m", "literal"}, "", false, []string{"hello", "--json", "-m", "literal"}},
		{"flag looking value", []string{"hello", "-m", "--literal"}, "--literal", false, []string{"hello"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tc.name, flag.ContinueOnError)
			var model string
			var jsonOutput bool
			fs.StringVar(&model, "m", "", "")
			fs.StringVar(&model, "model", "", "")
			fs.BoolVar(&jsonOutput, "json", false, "")
			if err := fs.Parse(interspersed(fs, tc.args)); err != nil {
				t.Fatal(err)
			}
			if model != tc.model || jsonOutput != tc.json || !reflect.DeepEqual(fs.Args(), tc.prompt) {
				t.Fatalf("got model %q json %v prompt %v; want %q %v %v", model, jsonOutput, fs.Args(), tc.model, tc.json, tc.prompt)
			}
		})
	}
}
func TestPromptSources(t *testing.T) {
	file := filepath.Join(t.TempDir(), "prompt.txt")
	if err := os.WriteFile(file, []byte("from file"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name              string
		args              []string
		file, stdin, want string
		fail              bool
	}{
		{name: "file", file: file, want: "from file"},
		{name: "stdin", stdin: "from stdin", want: "from stdin"},
		{name: "stdin sentinel", args: []string{"-"}, stdin: "from stdin", want: "from stdin"},
		{name: "file stdin sentinel", file: "-", stdin: "from stdin", want: "from stdin"},
		{name: "positional", args: []string{"hello", "world"}, want: "hello world"},
		{name: "leading omni space", args: []string{"/omni", "implement", "feature"}, want: "implement feature"},
		{name: "leading claude newline", stdin: "  /claude\nfix the bug", want: "fix the bug"},
		{name: "leading codex tab", stdin: "/codex\twrite unit tests", want: "write unit tests"},
		{name: "slash command without body preserved", args: []string{"/omni"}, want: "/omni"},
		{name: "non-matching slash prefix preserved", args: []string{"/omnibus", "route"}, want: "/omnibus route"},
		{name: "file and positional", args: []string{"hello"}, file: file, fail: true},
		{name: "file and stdin", file: file, stdin: "piped", fail: true},
		{name: "positional and stdin", args: []string{"hello"}, stdin: "piped", fail: true},
		{name: "file and sentinel", args: []string{"-"}, file: file, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := promptSource(context.Background(), tc.args, "", false, tc.file, strings.NewReader(tc.stdin))
			if (err != nil) != tc.fail || !tc.fail && got != tc.want {
				t.Fatalf("got %q, %v; want %q error %v", got, err, tc.want, tc.fail)
			}
		})
	}
}
func TestPromptSourceIdlePipe(t *testing.T) {
	for _, tc := range []struct {
		name, pending string
		args          []string
		want          string
		fail          bool
	}{
		{name: "positional with idle pipe", args: []string{"hello", "world"}, want: "hello world"},
		{name: "positional with pending data", args: []string{"hello"}, pending: "piped", fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if closeErr := errors.Join(reader.Close(), writer.Close()); closeErr != nil {
					t.Error(closeErr)
				}
			}()
			if tc.pending != "" {
				if _, err = writer.WriteString(tc.pending); err != nil {
					t.Fatal(err)
				}
			}
			// The writer stays open, as with a harness that never closes stdin.
			got, err := promptSource(context.Background(), tc.args, "", false, "", reader)
			if (err != nil) != tc.fail || !tc.fail && got != tc.want {
				t.Fatalf("promptSource() = %q, %v; want %q, error %v", got, err, tc.want, tc.fail)
			}
		})
	}
}

func TestV2CLI(t *testing.T) {
	dir := t.TempDir()
	prompt := filepath.Join(dir, "prompt.txt")
	output := filepath.Join(dir, "output.json")
	if err := os.WriteFile(prompt, []byte("implement a function"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		code  int
		file  bool
	}{
		{"short flags and file output", []string{"route", "-f", prompt, "-o", output, "-m", "opus", "-e", "high", "-s", "workspace-write", "-t", "5s", "-C", dir, "--quota-file", filepath.Join(dir, "quota.json")}, "", 0, true},
		{"interspersed route", []string{"route", "implement a function", "--json", "--quota-file", filepath.Join(dir, "quota.json")}, "", 0, false},
		{"file conflict", []string{"run", "hello", "-f", prompt, "--json"}, "", 2, false},
		{"stdin conflict", []string{"run", "-f", prompt, "--json"}, "other", 2, false},
		{"invalid progress", []string{"review", "hello", "--progress=invalid", "--json"}, "", 2, false},
		{"invalid max rounds", []string{"refine", "hello", "--max-rounds=0", "--json"}, "", 2, false},
		{"invalid severity", []string{"review", "hello", "--min-severity=unknown", "--json"}, "", 2, false},
		{"invalid author", []string{"review", "hello", "--author=unknown", "--json"}, "", 2, false},
		{"refine read-only", []string{"refine", "hello", "-s", "read-only", "--json"}, "", 2, false},
		{"review help", []string{"review", "--help"}, "", 0, false},
		{"refine help", []string{"refine", "--help"}, "", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, stderr bytes.Buffer
			got := runMain(context.Background(), tc.args, strings.NewReader(tc.stdin), &out, &stderr)
			if got != tc.code {
				t.Fatalf("got code %d, stdout %s stderr %s; want %d", got, &out, &stderr, tc.code)
			}
			if tc.file {
				data, err := os.ReadFile(output)
				if err != nil || !json.Valid(data) {
					t.Fatalf("got file %s err %v; want valid JSON file", data, err)
				}
				var summary map[string]any
				if err := json.Unmarshal(out.Bytes(), &summary); err != nil {
					t.Fatalf("stdout is not valid JSON summary: %s (%v)", &out, err)
				}
				if summary["output_file"] != output || summary["ok"] != true {
					t.Fatalf("got summary %v; want output_file=%q and ok=true", summary, output)
				}
			}
			if tc.code == 2 {
				var response runner.Response
				if err := json.Unmarshal(out.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.StopReason != "contract_error" {
					t.Fatalf("got reason %q, want contract_error", response.StopReason)
				}
			}
		})
	}
}
func TestAtomicOutput(t *testing.T) {
	for _, tc := range []struct {
		name      string
		directory bool
	}{{"replace file", false}, {"failed rename preserves destination", true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			target := filepath.Join(dir, "result")
			if tc.directory {
				if err := os.Mkdir(target, 0700); err != nil {
					t.Fatal(err)
				}
			} else {
				if err := os.WriteFile(target, []byte("old"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			err := atomicOutput(target, []byte("new"))
			if (err != nil) != tc.directory {
				t.Fatalf("got error %v, want error %v", err, tc.directory)
			}
			files, readErr := os.ReadDir(dir)
			if readErr != nil || len(files) != 1 {
				t.Fatalf("got files %v err %v, want no temporary files", files, readErr)
			}
			if !tc.directory {
				data, fileErr := os.ReadFile(target)
				if fileErr != nil || string(data) != "new" {
					t.Fatalf("got %q %v, want new", data, fileErr)
				}
			}
		})
	}
}

func TestEnhancementFlags(t *testing.T) {
	for _, tc := range []struct {
		name       string
		args       []string
		critic     string
		synthesize bool
		webSearch  string
	}{
		{name: "critic model", args: []string{"prompt", "--critic-model", "gpt-6-astra"}, critic: "gpt-6-astra"},
		{name: "synthesis", args: []string{"prompt", "--synthesize"}, synthesize: true},
		{name: "synthesis disabled", args: []string{"--synthesize=false", "prompt"}},
		{name: "live search", args: []string{"prompt", "--web-search", "live"}, webSearch: "live"},
		{name: "cached search", args: []string{"--web-search=cached", "prompt"}, webSearch: "cached"},
		{name: "short search alias", args: []string{"prompt", "-w", "live"}, webSearch: "live"},
		{name: "short search alias with equals", args: []string{"-w=cached", "prompt"}, webSearch: "cached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet(tc.name, flag.ContinueOnError)
			var req runner.Request
			var refine runner.RefineRequest
			var dual runner.DualRequest
			var jsonOutput bool
			var schemaSource, quotaPath, modelsFile, promptFile, promptFlag, outputFile, progress, minSeverity string
			var timeout time.Duration
			var contextFiles, verifyCommands stringsFlag
			var gitDiff bool
			var maxRounds int
			addCommonFlags(fs, &req, commonFlagOpts{
				jsonOutput:   &jsonOutput,
				schemaSource: &schemaSource,
				quotaPath:    &quotaPath,
				modelsFile:   &modelsFile,
				timeout:      &timeout,
				promptFile:   &promptFile,
				promptFlag:   &promptFlag,
				outputFile:   &outputFile,
				contextFiles: &contextFiles,
				gitDiff:      &gitDiff,
				progress:     &progress,
			})
			addRefineFlags(fs, &refine, &verifyCommands, &minSeverity, &maxRounds)
			addDualFlags(fs, &dual)
			if err := fs.Parse(interspersed(fs, tc.args)); err != nil {
				t.Fatal(err)
			}
			if refine.CriticModel != tc.critic || dual.Synthesize != tc.synthesize || req.WebSearch != tc.webSearch || !reflect.DeepEqual(fs.Args(), []string{"prompt"}) {
				t.Errorf("parsed critic = %q, synthesize = %v, search = %q, prompt = %v; want %q, %v, %q, [prompt]", refine.CriticModel, dual.Synthesize, req.WebSearch, fs.Args(), tc.critic, tc.synthesize, tc.webSearch)
			}
		})
	}
}

func TestEnhancementCLI(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		wantCode int
		wantText string
	}{
		{name: "same family critic", args: []string{"refine", "implement", "--provider=claude", "--critic-model=opus"}, wantCode: 2, wantText: "orthogonal provider family"},
		{name: "unknown critic", args: []string{"refine", "implement", "--critic-model=unknown"}, wantCode: 2, wantText: "unknown provider or model"},
		{name: "invalid search", args: []string{"run", "research", "--web-search=invalid", "--json"}, wantCode: 2, wantText: "invalid web search mode"},
		{name: "search routing", args: []string{"route", "research alternatives", "--web-search=live"}, wantText: `"provider":"codex"`},
		{name: "invalid short search alias", args: []string{"run", "research", "-w", "invalid", "--json"}, wantCode: 2, wantText: "invalid web search mode"},
		{name: "short rounds alias binds max rounds", args: []string{"refine", "implement", "-r", "0"}, wantCode: 2, wantText: "max rounds must be positive"},
		{name: "iterations alias binds max rounds", args: []string{"refine", "implement", "--max-iterations", "0"}, wantCode: 2, wantText: "max rounds must be positive"},
		{name: "rounds alias overrides max rounds", args: []string{"refine", "implement", "--max-rounds=2", "-r=0"}, wantCode: 2, wantText: "max rounds must be positive"},
		{name: "short rounds alias rejected on route", args: []string{"route", "implement", "-r", "2"}, wantCode: 2, wantText: "flag provided but not defined"},
		{name: "iterations alias rejected on route", args: []string{"route", "implement", "--max-iterations=2"}, wantCode: 2, wantText: "flag provided but not defined"},
		{name: "rounds alias help", args: []string{"refine", "--help"}, wantText: "-max-iterations"},
		{name: "synthesis help", args: []string{"dual", "--help"}, wantText: "-synthesize"},
		{name: "critic help", args: []string{"refine", "--help"}, wantText: "-critic-model"},
		{name: "search help", args: []string{"run", "--help"}, wantText: "-web-search"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string(nil), tc.args...), "--quota-file", filepath.Join(t.TempDir(), "quota.json"))
			var stdout, stderr bytes.Buffer
			code := runMain(context.Background(), args, strings.NewReader(""), &stdout, &stderr)
			if code != tc.wantCode || !strings.Contains(stdout.String(), tc.wantText) {
				t.Fatalf("runMain() = %d, stdout = %s, stderr = %s; want code %d and %q", code, &stdout, &stderr, tc.wantCode, tc.wantText)
			}
			if tc.wantCode == 2 {
				var response runner.Response
				if err := json.Unmarshal(stdout.Bytes(), &response); err != nil {
					t.Fatal(err)
				}
				if response.StopReason != "contract_error" {
					t.Errorf("StopReason = %q; want contract_error", response.StopReason)
				}
			}
		})
	}
}
