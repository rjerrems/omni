// Command omni-eval benchmarks omni against another build or native AGY.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/rjerrems/omni/internal/decision2"
	"github.com/rjerrems/omni/internal/eval"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := runMain(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

func runMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return runMainWithSuite(ctx, args, stdout, stderr, eval.RunSuite)
}

func runMainWithSuite(ctx context.Context, args []string, stdout, stderr io.Writer, runSuite func(context.Context, eval.SuiteConfig) (eval.SuiteResult, error)) int {
	flags := flag.NewFlagSet("omni-eval", flag.ContinueOnError)
	flags.SetOutput(stderr)
	manifest := flags.String("manifest", "~/.local/share/omni-eval/manifest.json", "benchmark manifest path")
	mode := flags.String("mode", "vs-native", "comparison mode (vs-native or ab)")
	aBin := flags.String("arm-a-bin", "omni", "arm A executable")
	aName := flags.String("arm-a-name", "", "arm A name (default omni in vs-native, omni-a in ab)")
	bBin := flags.String("arm-b-bin", "", "arm B executable (default agy in vs-native, omni in ab)")
	bName := flags.String("arm-b-name", "", "arm B name (default native-neon-high in vs-native, omni-b in ab)")
	modelsA := flags.String("models-a", "", "arm A models file")
	modelsB := flags.String("models-b", "", "arm B models file in ab mode")
	nativeModel := flags.String("native-model", "gemini-4-neon-high", "native AGY model")
	track := flags.String("track", "", "comma-separated track filter")
	task := flags.String("task", "", "comma-separated task ID filter")
	repeats := flags.Int("repeats", 1, "attempts per task and arm")
	validate := flags.Bool("validate", false, "validate reference holdouts and review patches")
	checkURLs := flags.Bool("check-urls", false, "run live HTTP checks on research citations")
	skipURLCheck := flags.Bool("skip-url-check", false, "deprecated: skip live citation checks (already disabled by default)")
	semanticJudge := flags.Bool("semantic-judge", semanticJudgeEnvEnabled(os.Getenv("OMNI_EVAL_SEMANTIC_JUDGE")),
		"enable Vertex AI semantic judging with deterministic fallback (opt-in via this flag or OMNI_EVAL_SEMANTIC_JUDGE).\n"+
			"Sends T3 defect metadata (IDs, file names, keywords, and descriptions) and truncated eligible findings, plus T5 task prompts, reports, and full checklist criteria (must_match and must_not_match patterns).\n"+
			"Separately, the omni Vertex decision model (OMNI_DECISION_MODEL=vertex or an enabled decision_model.providers list that includes vertex) sends bounded prompt, diff, finding, and output excerpts and full --verify command strings during refine stall detection. Do not embed secrets or tokens inline in --verify commands.")
	out := flags.String("out", "", "output directory (default ~/.local/share/omni-eval/results/<UTC timestamp>-<mode>)")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	fail := func(code int, err error) int {
		fmt.Fprintf(stderr, "omni-eval: %v\n", err)
		return code
	}
	if flags.NArg() > 0 {
		return fail(2, fmt.Errorf("unexpected positional argument %q", flags.Arg(0)))
	}
	if *checkURLs && *skipURLCheck {
		return fail(2, fmt.Errorf("--check-urls and --skip-url-check are mutually exclusive"))
	}
	if *mode != "vs-native" && *mode != "ab" {
		return fail(2, fmt.Errorf("invalid mode %q: want vs-native or ab", *mode))
	}
	if *repeats < 1 {
		return fail(2, fmt.Errorf("repeats must be at least 1"))
	}
	var flagErr error
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "manifest", "out", "arm-a-bin", "arm-a-name", "arm-b-bin", "arm-b-name", "native-model":
			if flagErr == nil && strings.TrimSpace(f.Value.String()) == "" {
				flagErr = fmt.Errorf("--%s cannot be blank", f.Name)
			}
		}
	})
	if flagErr != nil {
		return fail(2, flagErr)
	}
	tracks, err := parseFilter(*track, "track")
	if err != nil {
		return fail(2, err)
	}
	for _, value := range tracks {
		switch value {
		case "T1", "T2", "T3", "T5":
		default:
			return fail(2, fmt.Errorf("invalid track %q", value))
		}
	}
	tasks, err := parseFilter(*task, "task")
	if err != nil {
		return fail(2, err)
	}

	manifestPath, err := resolvePath(*manifest)
	if err != nil {
		return fail(1, fmt.Errorf("resolve manifest path: %w", err))
	}
	if *validate {
		m, dir, err := eval.LoadManifest(manifestPath)
		if err != nil {
			return fail(1, err)
		}
		m.Tasks = slices.DeleteFunc(m.Tasks, func(task eval.Task) bool {
			return (len(tracks) > 0 && !slices.Contains(tracks, task.Track)) ||
				(len(tasks) > 0 && !slices.Contains(tasks, task.ID))
		})
		exitCode := 0
		results := eval.ValidateManifest(ctx, m, dir)
		for _, result := range results {
			if result.Valid {
				fmt.Fprintf(stdout, "%s (%s): valid\n", result.TaskID, result.Track)
			} else {
				fmt.Fprintf(stderr, "%s (%s): invalid: %s\n", result.TaskID, result.Track, result.Error)
				exitCode = 1
			}
		}
		if err := ctx.Err(); err != nil {
			return fail(1, err)
		}
		fmt.Fprintf(stdout, "Validated %d task fixtures.\n", len(results))
		return exitCode
	}

	defaultAName, defaultBBin, defaultBName := "omni", "agy", "native-neon-high"
	if *mode == "ab" {
		defaultAName, defaultBBin, defaultBName = "omni-a", "omni", "omni-b"
	}
	if *aName == "" {
		*aName = defaultAName
	}
	if *bName == "" {
		*bName = defaultBName
	}
	if *bBin == "" {
		*bBin = defaultBBin
	}
	if *aName == *bName {
		return fail(2, fmt.Errorf("arm names must be distinct"))
	}
	if *mode == "vs-native" && *modelsB != "" {
		return fail(2, fmt.Errorf("--models-b requires ab mode"))
	}
	if *out == "" {
		*out = "~/.local/share/omni-eval/results/" + time.Now().UTC().Format("20060102T150405Z") + "-" + *mode
	}
	for _, path := range []*string{out, modelsA, modelsB} {
		if *path != "" {
			resolved, err := resolvePath(*path)
			if err != nil {
				return fail(1, fmt.Errorf("resolve path %q: %w", *path, err))
			}
			*path = resolved
		}
	}
	for _, bin := range []*string{aBin, bBin} {
		if strings.ContainsRune(*bin, filepath.Separator) {
			resolved, err := resolvePath(*bin)
			if err != nil {
				return fail(1, fmt.Errorf("resolve executable path %q: %w", *bin, err))
			}
			*bin = resolved
		}
	}

	a := eval.OmniArm{Spec: eval.ArmSpec{Name: *aName, Kind: "omni", Binary: *aBin, ModelsFile: *modelsA}}
	var b eval.Arm
	if *mode == "ab" {
		b = eval.OmniArm{Spec: eval.ArmSpec{Name: *bName, Kind: "omni", Binary: *bBin, ModelsFile: *modelsB}}
	} else {
		b = eval.NativeAGYArm{Spec: eval.ArmSpec{Name: *bName, Kind: "native-agy", Binary: *bBin, NativeModel: *nativeModel}}
	}
	suite := eval.SuiteConfig{
		Mode: *mode, ManifestPath: manifestPath, Repeats: *repeats, OutDir: *out,
		Arms:        []eval.SuiteArm{{Name: *aName, Arm: a}, {Name: *bName, Arm: b}},
		TrackFilter: tracks, TaskFilter: tasks, SkipURLCheck: !*checkURLs,
	}
	if *semanticJudge {
		// The project resolves from VERTEX_DECISION_PROJECT, GOOGLE_CLOUD_PROJECT, or GCLOUD_PROJECT;
		// an unset project or unavailable credentials fail open to deterministic grading.
		suite.SemanticJudge = decision2.NewClient(decision2.Options{})
	}
	res, err := runSuite(ctx, suite)
	if err != nil {
		return fail(1, err)
	}
	if _, err := io.WriteString(stdout, eval.RenderMarkdown(res)); err != nil {
		return fail(1, fmt.Errorf("print scorecard: %w", err))
	}
	if eval.HasInvariantFailure(res) {
		return 1
	}
	return 0
}

func semanticJudgeEnvEnabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseFilter(value, name string) ([]string, error) {
	if value == "" {
		return nil, nil
	}
	values := strings.Split(value, ",")
	for i, item := range values {
		values[i] = strings.TrimSpace(item)
		if values[i] == "" {
			return nil, fmt.Errorf("--%s contains an empty filter value", name)
		}
	}
	return values, nil
}

func resolvePath(value string) (string, error) {
	if value == "~" || strings.HasPrefix(value, "~/") {
		dir, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		value = filepath.Join(dir, strings.TrimPrefix(strings.TrimPrefix(value, "~"), "/"))
	}
	return filepath.Abs(value)
}
