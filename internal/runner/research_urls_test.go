package runner

import (
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestValidateAndNormalizeURL(t *testing.T) {
	tests := []struct {
		name   string
		in     string
		want   string
		wantOK bool
	}{
		{
			name:   "public https strips tracking and fragment",
			in:     "HTTPS://Example.ORG:443/path?utm_source=x&fbclid=1&keep=2&gclid=3&mc_cid=a&mc_eid=b&ref=c&ref_src=d#frag",
			want:   "https://example.org/path?keep=2",
			wantOK: true,
		},
		{
			name:   "http strips default port 80",
			in:     "http://docs.python.org:80/3/",
			want:   "http://docs.python.org/3/",
			wantOK: true,
		},
		{
			name:   "keeps non-default port and punycode tld",
			in:     "https://sub.example.xn--p1ai:8443/a",
			want:   "https://sub.example.xn--p1ai:8443/a",
			wantOK: true,
		},
		{name: "rejects localhost", in: "http://localhost:8080/api", wantOK: false},
		{name: "rejects dot localhost", in: "https://app.localhost/home", wantOK: false},
		{name: "rejects dot local", in: "https://printer.local/status", wantOK: false},
		{name: "rejects dot internal", in: "https://metadata.internal/latest", wantOK: false},
		{name: "rejects ipv4", in: "http://127.0.0.1/admin", wantOK: false},
		{name: "rejects private ipv4", in: "http://10.0.0.1/", wantOK: false},
		{name: "rejects ipv6", in: "http://[::1]:8080/", wantOK: false},
		{name: "rejects single label host", in: "https://intranet/docs", wantOK: false},
		{name: "rejects userinfo", in: "https://user:pass@example.com/", wantOK: false},
		{name: "rejects non-http scheme", in: "ftp://example.com/file", wantOK: false},
		{name: "rejects javascript", in: "javascript:alert(1)", wantOK: false},
		{name: "rejects double dot host", in: "https://a..b.com/", wantOK: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := validateAndNormalizeURL(tc.in)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("validateAndNormalizeURL(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

func TestIsPublicDNSName(t *testing.T) {
	if !isPublicDNSName("example.org") || !isPublicDNSName("a.b.co.uk") {
		t.Fatal("expected valid public DNS names to pass")
	}
	for _, bad := range []string{"localhost", "127.0.0.1", "foo.123", "-bad.com", "a..b.com"} {
		if isPublicDNSName(bad) {
			t.Fatalf("isPublicDNSName(%q) = true, want false", bad)
		}
	}
}

func TestResolveGroundingRedirectAndMarkdown(t *testing.T) {
	if !isGroundingRedirectURL("https://vertexaisearch.cloud.google.com/grounding-api-redirect/ABC") {
		t.Fatal("expected grounding redirect URL to match")
	}
	if isGroundingRedirectURL("https://example.org/grounding-api-redirect/ABC") {
		t.Fatal("unexpected match for non-vertex host")
	}

	// Non-grounding URL must be rejected without issuing any HTTP request.
	var zeroCalls int
	noReqClient := &http.Client{
		Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			zeroCalls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		}),
	}
	if got, ok := resolveGroundingRedirect(context.Background(), noReqClient, "https://example.org/other"); ok || got != "" || zeroCalls != 0 {
		t.Fatalf("expected non-grounding URL rejected with 0 requests, got (%q, %v, calls=%d)", got, ok, zeroCalls)
	}

	// HEAD -> 405 -> GET -> 302 with tracking query params -> normalized destination.
	var methods []string
	headToGetClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			methods = append(methods, r.Method)
			if r.Method == http.MethodHead {
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"https://example.org/final?utm_medium=ai&keep=1"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}
	const head405URL = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/HEAD405"
	if got, ok := resolveGroundingRedirect(context.Background(), headToGetClient, head405URL); !ok || got != "https://example.org/final?keep=1" {
		t.Fatalf("HEAD->GET fallback = (%q, %v), want normalized destination", got, ok)
	}
	if !slices.Equal(methods, []string{http.MethodHead, http.MethodGet}) {
		t.Fatalf("expected [HEAD GET] sequence, got %v", methods)
	}

	// Private Location must be rejected without following the redirect target.
	var ssrfCalls int
	ssrfClient := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			ssrfCalls++
			return &http.Response{
				StatusCode: http.StatusFound,
				Header:     http.Header{"Location": []string{"http://127.0.0.1/secret"}},
				Body:       io.NopCloser(strings.NewReader("")),
			}, nil
		}),
	}
	if got, ok := resolveGroundingRedirect(context.Background(), ssrfClient, head405URL); ok || got != "" || ssrfCalls != 1 {
		t.Fatalf("expected private Location rejected in 1 hop, got (%q, %v, calls=%d)", got, ok, ssrfCalls)
	}

	// Exercise resolveMarkdownRedirects concurrency, dedup, tracking strip, and ! image preservation.
	const redir1 = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/ONE"
	const redir2 = "https://vertexaisearch.cloud.google.com/grounding-api-redirect/TWO"
	var calls atomic.Int32
	resolver := func(_ context.Context, raw string) (string, bool) {
		calls.Add(1)
		if raw == redir1 {
			return "https://example.org/resolved-one", true
		}
		return "", false
	}

	in := strings.Join([]string{
		"See [Doc](" + redir1 + ") and again <" + redir1 + ">.",
		"Image ![Chart](" + redir1 + ") and unresolved ![Keep](" + redir2 + ").",
		"Cleaned https://example.org/clean?utm_source=test.",
		"Code `" + redir1 + "` stays untouched.",
	}, "\n")

	got := resolveMarkdownRedirects(context.Background(), in, resolver)
	if calls.Load() != 2 {
		t.Fatalf("expected 2 unique redirect resolutions, got %d", calls.Load())
	}
	want := strings.Join([]string{
		"See [Doc](https://example.org/resolved-one) and again <https://example.org/resolved-one>.",
		"Image ![Chart](https://example.org/resolved-one) and unresolved ![Keep](" + redir2 + ").",
		"Cleaned https://example.org/clean.",
		"Code `" + redir1 + "` stays untouched.",
	}, "\n")
	if got != want {
		t.Fatalf("resolveMarkdownRedirects mismatch:\ngot:\n%s\nwant:\n%s", got, want)
	}
}

func TestScanMarkdownURLsSkipsCodeAndPreservesSpans(t *testing.T) {
	in := strings.Join([]string{
		"Before https://example.org/one, mid.",
		"   ```go",
		"// https://example.org/in-backtick-fence",
		"```",
		"Unmatched ``` before fence",
		"~~~",
		"https://example.org/in-tilde-fence ```",
		"~~~",
		"Inline `https://example.org/inline` and ``https://example.org/double``.",
		`Escaped \! [NotImage](https://example.org/two) and ![Img](https://example.org/img).`,
		"Balanced [Link\nmultiline](https://example.org/wiki/Foo_(bar)).",
		"Code in label [Run `go test`](https://example.org/doc) and prose www.! end.",
	}, "\n")

	var urls []string
	var rebuilt strings.Builder
	scanMarkdownURLsMode(in, func(seg string) string {
		rebuilt.WriteString(seg)
		return seg
	}, true, func(m markdownURLMatch) string {
		if m.start != rebuilt.Len() {
			t.Fatalf("span start %d != rebuilt len %d", m.start, rebuilt.Len())
		}
		rebuilt.WriteString(in[m.start:m.end])
		urls = append(urls, m.rawURL)
		return in[m.start:m.end]
	})

	if rebuilt.String() != in {
		t.Fatalf("rebuilt input mismatch:\ngot:  %q\nwant: %q", rebuilt.String(), in)
	}
	wantURLs := []string{
		"https://example.org/one",
		"https://example.org/two",
		"https://example.org/img",
		"https://example.org/wiki/Foo_(bar)",
		"https://example.org/doc",
	}
	if !slices.Equal(urls, wantURLs) {
		t.Fatalf("scanned URLs = %v, want %v", urls, wantURLs)
	}
}

func TestScannerLinearScaling(t *testing.T) {
	start := time.Now()
	unmatchedBrackets := strings.Repeat("[", 20000)
	longParenTail := "https://example.org/" + strings.Repeat(")", 20000)
	var distinctBackticks strings.Builder
	for i := 1; i <= 250; i++ {
		distinctBackticks.WriteString(strings.Repeat("`", i))
		distinctBackticks.WriteByte(' ')
	}
	for _, s := range []string{unmatchedBrackets, longParenTail, distinctBackticks.String()} {
		_ = scanMarkdownURLsStrip(s, func(m markdownURLMatch) string { return m.rawToken })
	}
	nestedBracketsWithCode := strings.Repeat("[", 5000) + strings.Repeat("`a` ", 2000) + strings.Repeat("]", 5000)
	malformedDest := strings.Repeat("[x](", 5000)
	malformedDestWithSpace := strings.Repeat("[x](", 5000) + " "
	malformedDestWithTitle := strings.Repeat("[x](", 5000) + " \"title"
	for _, s := range []string{nestedBracketsWithCode, malformedDest, malformedDestWithSpace, malformedDestWithTitle} {
		_ = scanMarkdownURLsStrip(s, func(m markdownURLMatch) string { return m.rawToken })
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("scanner took too long on adversarial inputs: %v", elapsed)
	}
}

func TestScannerNestedMalformedOuterPreservesInnerLink(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantURL  string
		wantText string
	}{
		{
			name:     "unclosed outer paren preserves inner link",
			input:    "[x]([ok](https://example.org)",
			wantURL:  "https://example.org",
			wantText: "ok",
		},
		{
			name:     "non-http outer with title preserves inner link",
			input:    "[x]([ok](https://example.org \"t\")",
			wantURL:  "https://example.org",
			wantText: "ok",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var matches []markdownURLMatch
			_ = scanMarkdownURLs(tc.input, func(m markdownURLMatch) string {
				matches = append(matches, m)
				return m.rawToken
			})
			if len(matches) != 1 || !matches[0].isLink || matches[0].linkText != tc.wantText || matches[0].rawURL != tc.wantURL {
				t.Fatalf("got matches %+v, want single link (%q -> %q)", matches, tc.wantText, tc.wantURL)
			}
		})
	}
}

func TestIndexMarkdownSources(t *testing.T) {
	memos := []discoveredBrief{
		{
			Family: "codex",
			Brief: strings.Join([]string{
				"Claim [Nature][nat] and [www.nature.com](https://www.nature.com/article?utm_source=x).",
				"Pre-existing [S2] and `code [S3]` and [Local](http://localhost:8080/bad).",
				"Empty [KeepLabel]() and ![AltEmpty](<>) and prose www.!.",
				"Code label [Run `go test`](https://example.org/doc).",
				"Angle <https://example.org/shared> and [Dup][nat].",
				"",
				"[nat]: https://www.nature.com/article",
			}, "\n"),
		},
		{
			Family: "claude",
			Brief:  "Corroborates http://example.org/shared and [Collapsed][].",
		},
	}
	errata := "Audit confirms https://example.org/shared and adds [Spec][spec].\n\n[spec]: https://spec.example.org/v1"

	sources, indexed, indexedErrata := indexMarkdownSources(memos, errata, "gemini")

	if len(sources) != 4 {
		t.Fatalf("expected 4 sources, got %d: %+v", len(sources), sources)
	}
	if sources[0].URL != "https://www.nature.com/article" || sources[0].Title != "Nature" || !slices.Equal(sources[0].OriginFamilies, []string{"codex"}) {
		t.Fatalf("unexpected S1: %+v", sources[0])
	}
	if sources[1].URL != "https://example.org/doc" || sources[1].Title != "Run `go test`" {
		t.Fatalf("unexpected S2: %+v", sources[1])
	}
	if sources[2].URL != "https://example.org/shared" || !slices.Equal(sources[2].OriginFamilies, []string{"codex", "claude", "gemini"}) {
		t.Fatalf("unexpected S3: %+v", sources[2])
	}
	if sources[3].URL != "https://spec.example.org/v1" || !slices.Equal(sources[3].OriginFamilies, []string{"gemini"}) {
		t.Fatalf("unexpected S4: %+v", sources[3])
	}
	for _, want := range []string{
		"Nature [S1]",
		"www.nature.com [S1]",
		"(ref S2)",
		"`code [S3]`",
		"and Local.",
		"Empty KeepLabel and AltEmpty and prose www.!.",
		"Code label Run `go test` [S2].",
	} {
		if !strings.Contains(indexed[0].Brief, want) {
			t.Fatalf("expected %q in indexed memo:\n%s", want, indexed[0].Brief)
		}
	}
	if strings.Contains(indexed[0].Brief, "[nat]:") || strings.Contains(indexedErrata, "[spec]:") {
		t.Fatal("reference definitions must be removed after indexing")
	}
	if !strings.Contains(indexedErrata, "Spec [S4]") {
		t.Fatalf("expected errata ref link resolved to Spec [S4], got %q", indexedErrata)
	}
}

func TestExtractAndStripVerificationTargets(t *testing.T) {
	md := "# Report\n\nBody [A](https://example.org/a).\n\n```\n## Verification Targets\nnot a heading\n```\n\n## Verification Targets\n\n1. T1 price\n```go\n## Sources\n```\n2. T2\n\n## Open Questions\n\nTail."
	body, targets := extractAndStripVerificationTargets(md)
	if !strings.Contains(body, "```\n## Verification Targets\nnot a heading\n```") || !strings.Contains(body, "## Open Questions\n\nTail.") {
		t.Fatalf("fenced heading or following section lost:\n%s", body)
	}
	if strings.Contains(body, "T1 price") {
		t.Fatalf("targets left in body:\n%s", body)
	}
	if !strings.HasPrefix(targets, "1. T1 price") || !strings.Contains(targets, "2. T2") || !strings.Contains(targets, "## Sources") || strings.Contains(targets, "Tail.") {
		t.Fatalf("targets = %q", targets)
	}
	if b, tg := extractAndStripVerificationTargets("No targets here."); b != "No targets here." || tg != "" {
		t.Fatalf("no-op = %q, %q", b, tg)
	}
}

func TestTrimAuditPreamble(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"verdict first", "I didn't write a plan file.\n\n### Verdict Impact\n\n- x", "### Verdict Impact\n\n- x"},
		{"errata heading", "Chatter\n## Verification Errata\n\n### Corrections & Qualifications\n- y", "## Verification Errata\n\n### Corrections & Qualifications\n- y"},
		{"first h3", "Chatter\n### Corrections & Qualifications\n- y", "### Corrections & Qualifications\n- y"},
		{"fenced verdict ignored", "```\n### Verdict Impact\n```\n### Verdict Impact\n- z", "### Verdict Impact\n- z"},
		{"no headings", "  plain  ", "plain"},
	} {
		if got := trimAuditPreamble(tc.in); got != tc.want {
			t.Errorf("%s: trimAuditPreamble = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestExtractAuditSummary(t *testing.T) {
	for _, tc := range []struct {
		name, in, wantImpact string
		wantMaterial         bool
	}{
		{"clean", "### Verdict Impact\n\nNo material corrections or omissions found.\n\n### Corrections & Qualifications\n- None", "No material corrections or omissions found.", false},
		{"clean case", "### Verdict Impact\n\nno material corrections or omissions found", "no material corrections or omissions found", false},
		{"material", "### Verdict Impact\n\n- A\n- B\n\n### Corrections & Qualifications\n- C", "- A\n- B", true},
		{"empty verdict with findings", "### Verdict Impact\n\n### Material Omissions & Implementation Traps\n- Quota trap", "", true},
		{"clean verdict contradicted by correction", "### Verdict Impact\n\nNo material corrections or omissions found.\n\n### Corrections & Qualifications\n- Price is wrong", "No material corrections or omissions found.", true},
		{"clean phrase inside a larger verdict", "### Verdict Impact\n\n- No material corrections or omissions found, except the price is wrong.", "- No material corrections or omissions found, except the price is wrong.", true},
		{"clean verdict with citation-only line", "### Verdict Impact\n\nNo material corrections or omissions found.\nSee [S1], [S2].", "No material corrections or omissions found.\nSee [S1], [S2].", false},
		{"clean verdict followed by substantive Per line", "### Verdict Impact\n\nNo material corrections or omissions found.\nPer the vendor documentation, quota is 100 rpm [S3].", "No material corrections or omissions found.\nPer the vendor documentation, quota is 100 rpm [S3].", true},
		{"missing verdict", "### Corrections & Qualifications\n- C", "", true},
	} {
		impact, material := extractAuditSummary(tc.in)
		if impact != tc.wantImpact || material != tc.wantMaterial {
			t.Errorf("%s: got (%q, %v), want (%q, %v)", tc.name, impact, material, tc.wantImpact, tc.wantMaterial)
		}
	}
}

func TestAssembleResearchMarkdown(t *testing.T) {
	primary := "# Answer\n\nUse X per [One](https://one.example.org) and [Shared](https://shared.example.org/p).\n\n" +
		"| Opt | Price |\n|---|---|\n| X | Est. (secondary) |\n\n## Sources\n\n- fake\n\n## Verification Targets\n\n1. T1\n\n```\nunclosed"
	t.Run("material findings banner", func(t *testing.T) {
		audit := "I didn't write a plan file.\n\n### Verdict Impact\n\n- Quota cliff per [Two](https://two.example.org).\n\n" +
			"### Corrections & Qualifications\n\n- See [Shared again](http://shared.example.org/p).\n\n## Sources\n\n- fake2"
		md, sources := assembleResearchMarkdown(primary, "agy", audit, "claude", "claude-opus-5-5")
		if !strings.HasPrefix(md, "> [!IMPORTANT]\n> **Independent verification found material corrections (claude claude-opus-5-5):**\n>\n> - Quota cliff per Two [S3].\n") {
			t.Fatalf("banner missing:\n%s", md)
		}
		if len(sources) != 3 || sources[0].URL != "https://one.example.org" || sources[1].URL != "https://shared.example.org/p" || sources[2].URL != "https://two.example.org" {
			t.Fatalf("sources = %+v", sources)
		}
		if !slices.Equal(sources[1].OriginFamilies, []string{"agy", "claude"}) {
			t.Fatalf("shared origins = %v", sources[1].OriginFamilies)
		}
		for _, want := range []string{"One [S1]", "Shared [S2]", "Shared again [S2]", "## Independent Verification & Blind-Spot Audit\n\n### Verdict Impact", "Est. (secondary)", "\n\n## Sources\n\n- S1: [One](https://one.example.org)\n"} {
			if !strings.Contains(md, want) {
				t.Errorf("missing %q in:\n%s", want, md)
			}
		}
		for _, bad := range []string{"plan file", "Verification Targets", "fake", "https://shared"} {
			if strings.Contains(strings.SplitN(md, "## Sources", 2)[0], bad) {
				t.Errorf("unexpected %q in:\n%s", bad, md)
			}
		}
		if strings.Count(md, "## Sources") != 1 {
			t.Errorf("want one Sources section:\n%s", md)
		}
	})
	t.Run("clean pass has note not banner", func(t *testing.T) {
		md, _ := assembleResearchMarkdown(primary, "agy", "### Verdict Impact\n\nNo material corrections or omissions found.", "claude", "m")
		if strings.Contains(md, "[!IMPORTANT]") || !strings.Contains(md, "## Independent Verification & Blind-Spot Audit\n\nIndependent cross-family verification found no material corrections or omissions.") {
			t.Fatalf("clean pass malformed:\n%s", md)
		}
	})
	t.Run("contradictory clean verdict shows warning banner and keeps findings", func(t *testing.T) {
		audit := "### Verdict Impact\n\nNo material corrections or omissions found.\n\n### Material Omissions & Implementation Traps\n\n- Hard quota cliff at 100 req/min."
		md, _ := assembleResearchMarkdown(primary, "agy", audit, "claude", "m")
		if !strings.HasPrefix(md, "> [!IMPORTANT]") || !strings.Contains(md, "inconsistent with its findings") || !strings.Contains(md, "Hard quota cliff") || strings.Contains(md, "found no material corrections") {
			t.Fatalf("findings dropped or banner missing:\n%s", md)
		}
	})
	t.Run("substantive Per line after clean verdict is not a clean pass", func(t *testing.T) {
		audit := "### Verdict Impact\n\nNo material corrections or omissions found.\nPer the vendor documentation, the recommended plan has a hard quota of 100 requests per minute [S3]."
		md, _ := assembleResearchMarkdown(primary, "agy", audit, "claude", "m")
		if !strings.HasPrefix(md, "> [!IMPORTANT]") || !strings.Contains(md, "hard quota of 100 requests per minute") || strings.Contains(md, "found no material corrections") {
			t.Fatalf("correction discarded:\n%s", md)
		}
	})
	t.Run("correction written as link text after clean verdict is not a clean pass", func(t *testing.T) {
		audit := "### Verdict Impact\n\nNo material corrections or omissions found.\nSee [The recommended plan has a hard quota of 100 requests per minute](https://example.org/quota).\n\n" +
			"### Corrections & Qualifications\n\n### Material Omissions & Implementation Traps\n"
		if _, material := extractAuditSummary(audit); !material {
			t.Fatalf("un-indexed audit classified clean")
		}
		md, _ := assembleResearchMarkdown(primary, "agy", audit, "claude", "m")
		if !strings.HasPrefix(md, "> [!IMPORTANT]") || !strings.Contains(md, "The recommended plan has a hard quota of 100 requests per minute") || strings.Contains(md, "found no material corrections") {
			t.Fatalf("link-text correction discarded:\n%s", md)
		}
	})
	t.Run("short link-text correction after clean verdict is not a clean pass", func(t *testing.T) {
		audit := "### Verdict Impact\n\nNo material corrections or omissions found.\nSee [Quota is 100](https://example.org/quota).\n\n" +
			"### Corrections & Qualifications\n\n### Material Omissions & Implementation Traps\n"
		if _, material := extractAuditSummary(audit); !material {
			t.Fatalf("un-indexed audit classified clean")
		}
		indexed := "### Verdict Impact\n\nNo material corrections or omissions found.\nSee Quota is 100 [S1].\n\n" +
			"### Corrections & Qualifications\n\n### Material Omissions & Implementation Traps\n"
		if _, material := extractAuditSummary(indexed); !material {
			t.Fatalf("indexed audit classified clean")
		}
		md, _ := assembleResearchMarkdown(primary, "agy", audit, "claude", "m")
		if !strings.HasPrefix(md, "> [!IMPORTANT]") || !strings.Contains(md, "Quota is 100") || strings.Contains(md, "found no material corrections") {
			t.Fatalf("short link-text correction discarded:\n%s", md)
		}
	})
	t.Run("leading indentation is preserved", func(t *testing.T) {
		md, _ := assembleResearchMarkdown("\n    indented code\n\nafter", "agy", "", "", "")
		if !strings.HasPrefix(md, "    indented code\n") {
			t.Fatalf("indentation lost: %q", md)
		}
	})
	t.Run("no audit emits canonical stage 1 only", func(t *testing.T) {
		md, sources := assembleResearchMarkdown(primary, "agy", "", "", "")
		if strings.Contains(md, "Independent Verification") || strings.Contains(md, "[!IMPORTANT]") || len(sources) != 2 || !strings.HasPrefix(md, "# Answer") {
			t.Fatalf("unexpected output (%d sources):\n%s", len(sources), md)
		}
	})
	t.Run("open fence closed before audit section", func(t *testing.T) {
		md, _ := assembleResearchMarkdown("P\n```\nunclosed", "agy", "### Verdict Impact\n\n- A", "claude", "")
		if !strings.Contains(md, "unclosed\n```\n\n## Independent Verification") {
			t.Fatalf("fence not closed:\n%s", md)
		}
	})
	t.Run("leading errata heading is not duplicated", func(t *testing.T) {
		md, _ := assembleResearchMarkdown("P", "agy", "## Verification Errata\n\n### Verdict Impact\n\n- A", "claude", "")
		if strings.Contains(md, "Verification Errata") || !strings.Contains(md, "(claude)") {
			t.Fatalf("unexpected output:\n%s", md)
		}
	})
}

func TestCloseOpenFenceAndTruncateUTF8(t *testing.T) {
	if got := closeOpenFence("a\n```go\ncode"); got != "a\n```go\ncode\n```\n" {
		t.Fatalf("closeOpenFence = %q", got)
	}
	if got := truncateUTF8Bytes("café world", 4); got != "caf\n\n[truncated]" {
		t.Fatalf("truncateUTF8Bytes = %q", got)
	}
}
