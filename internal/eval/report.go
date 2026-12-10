package eval

import (
	"fmt"
	"slices"
	"strings"
)

// HasInvariantFailure reports whether any attempt violated an evaluation invariant.
func HasInvariantFailure(res SuiteResult) bool {
	return slices.ContainsFunc(res.Records, func(rec RunRecord) bool {
		return invariantReason(rec) != ""
	})
}

func invariantReason(rec RunRecord) string {
	if rec.InvariantFailure != "" {
		return rec.InvariantFailure
	}
	if rec.Arm.NativeLeakDetected {
		return nativeLeakReason(rec.Arm)
	}
	return ""
}

// RenderMarkdown renders the suite scorecard in manifest and arm order.
func RenderMarkdown(res SuiteResult) string {
	var b strings.Builder
	b.WriteString("# Omni Eval scorecard\n\n")
	fmt.Fprintf(&b, "- Mode: %s\n- Arms: %s\n- Manifest: %s\n- Tasks: %d\n- Repeats: %d\n",
		markdownText(res.Mode), markdownText(strings.Join(res.Arms, ", ")), markdownText(res.ManifestPath), res.TaskCount, res.Repeats)
	b.WriteString("\nBenchmarks agent-runner engine directly, not host SKILL.md routing.\n")

	b.WriteString("\n## Arm summary\n\n")
	b.WriteString("| Arm | Pass/Total (excl. infra) | Defect Escapes | Invariant Violations | Infra Errors | p50 Wall Time (s) | Total Tokens | Est. $/Pass |\n")
	b.WriteString("| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |\n")

	byArm := make(map[string][]RunRecord)
	for _, rec := range res.Records {
		byArm[rec.ArmName] = append(byArm[rec.ArmName], rec)
	}
	for _, arm := range res.Arms {
		writeArmSummary(&b, arm, byArm[arm])
	}
	writeTrackSummary(&b, res.Arms, byArm)
	writePairedOutcomes(&b, res)
	writeInvariantGate(&b, res)
	return b.String()
}

func writeArmSummary(b *strings.Builder, arm string, records []RunRecord) {
	var passed, infra, escapes, invariants, tokens int
	var cost float64
	durations := make([]float64, 0, len(records))
	for _, rec := range records {
		if rec.Arm.InfraError {
			infra++
		} else if rec.Passed {
			passed++
		}
		if rec.DefectEscaped {
			escapes++
		}
		if invariantReason(rec) != "" {
			invariants++
		}
		tokens += rec.Arm.TokensUsed
		cost += rec.Arm.EstimatedCostUSD
		durations = append(durations, rec.Arm.DurationSeconds)
	}
	p50 := "—"
	if n := len(durations); n > 0 {
		slices.Sort(durations)
		p50 = fmt.Sprintf("%.2f", (durations[(n-1)/2]+durations[n/2])/2)
	}
	costPerPass := "—"
	if passed > 0 {
		costPerPass = fmt.Sprintf("$%.4f", cost/float64(passed))
	}
	fmt.Fprintf(b, "| %s | %d/%d | %d | %d | %d | %s | %d | %s |\n",
		markdownText(arm), passed, len(records)-infra, escapes, invariants, infra, p50, tokens, costPerPass)
}

type trackStats struct {
	runs, holdout, escapes int
	matched, expected      int
	cleanFalsePositives    int
	checklistPassed        int
	checklistTotal         int
	urlsOK                 int
	urlsUnverifiable       int
	urlsBroken             int
	urlsChecked            int
}

func writeTrackSummary(b *strings.Builder, arms []string, byArm map[string][]RunRecord) {
	b.WriteString("\n## Per-track summary\n\n")
	b.WriteString("| Track | Arm | Holdout pass | Defect escapes | Recall | Clean FP | Checklist | URLs OK / Unverifiable / Broken (checked) |\n")
	b.WriteString("| --- | --- | ---: | ---: | ---: | ---: | ---: | ---: |\n")
	for _, track := range []string{"T1", "T2", "T3", "T5"} {
		for _, arm := range arms {
			var stats trackStats
			for _, rec := range byArm[arm] {
				if rec.Track != track || rec.Arm.InfraError {
					continue
				}
				stats.runs++
				if rec.HoldoutPassed {
					stats.holdout++
				}
				if rec.DefectEscaped {
					stats.escapes++
				}
				if grade := rec.Review; grade != nil {
					stats.matched += grade.MatchedCount
					stats.expected += grade.ExpectedCount
					stats.cleanFalsePositives += grade.CleanFalsePositives
				}
				if grade := rec.Research; grade != nil {
					stats.checklistPassed += grade.ChecklistPassed
					stats.checklistTotal += grade.ChecklistTotal
					stats.urlsOK += grade.URLsOK
					stats.urlsUnverifiable += grade.URLsUnverifiable
					stats.urlsBroken += grade.URLsBroken
					stats.urlsChecked += grade.URLsChecked
				}
			}

			holdout, escapes, recall, cleanFP, checklist, urls := "—", "—", "—", "—", "—", "—"
			switch track {
			case "T1", "T2":
				holdout = fmt.Sprintf("%d/%d", stats.holdout, stats.runs)
				escapes = fmt.Sprint(stats.escapes)
			case "T3":
				if stats.expected > 0 {
					recall = fmt.Sprintf("%.1f%% (%d/%d)", 100*float64(stats.matched)/float64(stats.expected), stats.matched, stats.expected)
				}
				cleanFP = fmt.Sprint(stats.cleanFalsePositives)
			case "T5":
				checklist = fmt.Sprintf("%d/%d", stats.checklistPassed, stats.checklistTotal)
				urls = fmt.Sprintf("%d / %d / %d (%d)", stats.urlsOK, stats.urlsUnverifiable, stats.urlsBroken, stats.urlsChecked)
			}
			fmt.Fprintf(b, "| %s | %s | %s | %s | %s | %s | %s | %s |\n", track, markdownText(arm), holdout, escapes, recall, cleanFP, checklist, urls)
		}
	}
}

func writePairedOutcomes(b *strings.Builder, res SuiteResult) {
	b.WriteString("\n## Per-task paired outcomes\n\n| Task ID | Track | Repeat |")
	for i, arm := range res.Arms {
		fmt.Fprintf(b, " Arm %c (%s) |", 'A'+i, markdownText(arm))
	}
	b.WriteString(" Note |\n| --- | --- | ---: |" + strings.Repeat(" --- |", len(res.Arms)+1) + "\n")

	type attemptKey struct {
		id, track string
		repeat    int
	}
	var order []attemptKey
	pairs := make(map[attemptKey]map[string]RunRecord)
	for _, rec := range res.Records {
		key := attemptKey{rec.TaskID, rec.Track, rec.Repeat}
		if pairs[key] == nil {
			order = append(order, key)
			pairs[key] = make(map[string]RunRecord)
		}
		pairs[key][rec.ArmName] = rec
	}
	for _, key := range order {
		fmt.Fprintf(b, "| %s | %s | %d |", markdownText(key.id), markdownText(key.track), key.repeat)
		pair := pairs[key]
		var notes []string
		for _, arm := range res.Arms {
			if rec, ok := pair[arm]; ok {
				fmt.Fprintf(b, " %s |", markdownText(attemptOutcome(rec)))
				if rec.UsedForTuning && len(notes) == 0 {
					notes = append(notes, "used_for_tuning")
				}
			} else {
				b.WriteString(" — |")
			}
		}
		if res.Mode == "ab" && len(res.Arms) >= 2 {
			a, okA := pair[res.Arms[0]]
			c, okB := pair[res.Arms[1]]
			if okA && okB && routingDiffers(a.Arm, c.Arm) {
				notes = append(notes, "routing_diff")
			}
		}
		fmt.Fprintf(b, " %s |\n", strings.Join(notes, ", "))
	}
}

func attemptOutcome(rec RunRecord) string {
	outcome := "FAIL"
	switch {
	case rec.Arm.InfraError:
		outcome = "INFRA ERROR"
	case rec.Passed:
		outcome = "PASS"
	}
	var models []string
	if rec.Arm.Builder != "" || rec.Arm.BuilderModel != "" {
		models = append(models, "builder "+modelLabel(rec.Arm.Builder, rec.Arm.BuilderModel))
	}
	var criticLabel string
	if rec.Arm.Critic != "" || rec.Arm.CriticModel != "" {
		criticLabel = modelLabel(rec.Arm.Critic, rec.Arm.CriticModel)
		models = append(models, "critic "+criticLabel)
	}
	seenReviewers := make(map[string]bool)
	for _, r := range rec.Arm.Reviewers {
		if r == "" || r == criticLabel || seenReviewers[r] {
			continue
		}
		seenReviewers[r] = true
		models = append(models, r)
	}
	if len(models) == 0 && (rec.Arm.Provider != "" || rec.Arm.Model != "") {
		models = append(models, modelLabel(rec.Arm.Provider, rec.Arm.Model))
	}
	if len(models) > 0 {
		outcome += " · " + strings.Join(models, ", ")
	}
	return fmt.Sprintf("%s · %.2fs", outcome, rec.Arm.DurationSeconds)
}

func modelLabel(provider, model string) string {
	if provider == "" {
		return model
	}
	if model == "" {
		return provider
	}
	return provider + "/" + model
}

func routingDiffers(a, b ArmResult) bool {
	differs := func(left, right string) bool {
		return left != "" && right != "" && left != right
	}
	return differs(a.Builder, b.Builder) || differs(a.BuilderModel, b.BuilderModel) ||
		differs(a.Critic, b.Critic) || differs(a.CriticModel, b.CriticModel) ||
		(len(a.Reviewers) > 0 && len(b.Reviewers) > 0 && !slices.Equal(a.Reviewers, b.Reviewers)) ||
		differs(a.Provider, b.Provider) || differs(a.Model, b.Model)
}

func writeInvariantGate(b *strings.Builder, res SuiteResult) {
	b.WriteString("\n## Invariant gate\n\n")
	if !HasInvariantFailure(res) {
		b.WriteString("**PASS**\n")
		return
	}
	b.WriteString("**FAIL**\n\n")
	for _, rec := range res.Records {
		if reason := invariantReason(rec); reason != "" {
			fmt.Fprintf(b, "- %s / %s / repeat %d: %s\n",
				markdownText(rec.TaskID), markdownText(rec.ArmName), rec.Repeat, markdownText(reason))
		}
	}
}

var markdownEscapes = strings.NewReplacer(
	"\\", "\\\\", "|", "\\|", "<", "&lt;", ">", "&gt;", "\r\n", "<br>", "\n", "<br>", "\r", "<br>",
)

func markdownText(s string) string {
	return markdownEscapes.Replace(s)
}
