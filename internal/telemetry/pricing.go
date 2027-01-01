package telemetry

import "strings"

// PricingVersion identifies the reference price table.
const PricingVersion = "2027-01-v1"

// ModelPricing is a reference price per 1M tokens in USD.
type ModelPricing struct {
	UncachedInputPer1M float64
	CachedInputPer1M   float64
	OutputPer1M        float64
}

// ReferencePricing holds reference (list-price equivalent) rates used only to
// ESTIMATE spend for providers that do not report cost (Codex, AGY). Estimates
// are never mixed into reported cost. Keys are "provider/model".
//
// Token rules:
//   - AGY and Claude record input_tokens as uncached input already.
//   - Codex historically recorded cache-inclusive input_tokens. Rule: when
//     events lacking the input_uncached marker subtract cached_tokens once;
//     events with the marker are already uncached.
//   - Codex and Claude output_tokens include reasoning/thinking; AGY reasoning
//     tokens are billed at the output rate in addition to output.
var ReferencePricing = map[string]ModelPricing{
	"codex/gpt-6-astra":            {UncachedInputPer1M: 1.25, CachedInputPer1M: 0.125, OutputPer1M: 10.00},
	"codex/gpt-6.1-sol":            {UncachedInputPer1M: 2.50, CachedInputPer1M: 0.25, OutputPer1M: 15.00},
	"codex/gpt-6.3-astra":          {UncachedInputPer1M: 8.00, CachedInputPer1M: 0.40, OutputPer1M: 40.00},
	"codex/gpt-6.2-astra":          {UncachedInputPer1M: 8.00, CachedInputPer1M: 0.40, OutputPer1M: 40.00},
	"codex/gpt-6.2-sol":            {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.10, OutputPer1M: 10.00},
	"codex/gpt-6.1-terra":          {UncachedInputPer1M: 1.00, CachedInputPer1M: 0.05, OutputPer1M: 5.00},
	"codex/gpt-6-luna":             {UncachedInputPer1M: 0.10, CachedInputPer1M: 0.01, OutputPer1M: 0.50},
	"claude/claude-haiku-5-5":      {UncachedInputPer1M: 1.00, CachedInputPer1M: 0.10, OutputPer1M: 5.00},
	"claude/claude-sonnet-5-5":     {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.10, OutputPer1M: 10.00},
	"claude/claude-opus-5-5":       {UncachedInputPer1M: 4.00, CachedInputPer1M: 0.20, OutputPer1M: 20.00},
	"claude/claude-sonnet-5-6":     {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.10, OutputPer1M: 10.00},
	"claude/claude-opus-5-6":       {UncachedInputPer1M: 4.00, CachedInputPer1M: 0.20, OutputPer1M: 20.00},
	"agy/gemini-4-carbon-high":     {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
	"agy/gemini-4-neon-low":        {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
	"agy/gemini-4-neon-medium":     {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
	"agy/gemini-4-neon-high":       {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
	"agy/gemini-4-neon-xhigh":      {UncachedInputPer1M: 2.00, CachedInputPer1M: 0.20, OutputPer1M: 12.00},
	"agy/gemini-4-hydrogen-low":    {UncachedInputPer1M: 0.10, CachedInputPer1M: 0.01, OutputPer1M: 0.40},
	"agy/gemini-4-hydrogen-medium": {UncachedInputPer1M: 0.30, CachedInputPer1M: 0.03, OutputPer1M: 2.50},
	"agy/gemini-4-hydrogen-high":   {UncachedInputPer1M: 0.30, CachedInputPer1M: 0.03, OutputPer1M: 2.50},
	"agy/gemini-4-hydrogen-xhigh":  {UncachedInputPer1M: 0.30, CachedInputPer1M: 0.03, OutputPer1M: 2.50},
	"agy/gemini-helium-low":        {UncachedInputPer1M: 1.50, CachedInputPer1M: 0.075, OutputPer1M: 7.50},
	"agy/gemini-helium-medium":     {UncachedInputPer1M: 1.50, CachedInputPer1M: 0.075, OutputPer1M: 7.50},
	"agy/gemini-helium-high":       {UncachedInputPer1M: 1.50, CachedInputPer1M: 0.075, OutputPer1M: 7.50},
	"agy/gemini-helium-xhigh":      {UncachedInputPer1M: 1.50, CachedInputPer1M: 0.075, OutputPer1M: 7.50},
}

// EstimateCostUSD estimates equivalent spend from already-uncached input,
// cached input, output and reasoning tokens. ok is false for unknown models.
func EstimateCostUSD(provider, model string, inputUncached, cached, output, reasoning int) (float64, bool) {
	p, ok := ReferencePricing[strings.ToLower(provider)+"/"+strings.ToLower(model)]
	if !ok {
		return 0, false
	}
	if strings.EqualFold(provider, "codex") || strings.EqualFold(provider, "claude") {
		// Codex and Claude output already include reasoning; do not bill it twice.
		reasoning = 0
	}
	cost := float64(max(0, inputUncached))*p.UncachedInputPer1M +
		float64(max(0, cached))*p.CachedInputPer1M +
		float64(max(0, output)+max(0, reasoning))*p.OutputPer1M
	return cost / 1e6, true
}

// uncachedForEstimate applies the per-provider input normalization rule.
// Events with InputUncached set already store uncached input. Historical
// Codex events (marker absent) stored cache-inclusive input, so cached tokens
// are subtracted once (floored at 0).
func uncachedForEstimate(provider string, u *NormalizedUsage) int {
	if strings.EqualFold(provider, "codex") && !u.InputUncached {
		return max(0, u.InputTokens-u.CachedTokens)
	}
	return max(0, u.InputTokens)
}

// reasoningForEstimate returns reasoning tokens to bill separately. Codex
// output_tokens already include reasoning, so none is added.
func reasoningForEstimate(provider string, u *NormalizedUsage) int {
	if strings.EqualFold(provider, "codex") || strings.EqualFold(provider, "claude") {
		return 0
	}
	return u.ReasoningTokens
}
