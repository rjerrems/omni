package runner

import (
	"context"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ResearchSource is a validated, canonicalized source cited in a research report.
type ResearchSource struct {
	ID             string   `json:"id"`
	URL            string   `json:"url"`
	Title          string   `json:"title,omitempty"`
	OriginFamilies []string `json:"origin_families,omitempty"`
}

// ResearchBrief is a discovery track's Markdown memo.
type ResearchBrief struct {
	Family string `json:"family"`
	Model  string `json:"model,omitempty"`
	Lens   string `json:"lens,omitempty"`
	Brief  string `json:"brief"`
}

type discoveredBrief struct {
	Family string
	Model  string
	Lens   string
	Brief  string
}

var (
	dnsLabelRe       = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	tldAlphaRe       = regexp.MustCompile(`^[a-z]{2,63}$`)
	tldPunycodeRe    = regexp.MustCompile(`^xn--[a-z0-9]{1,59}$`)
	sourceCitationRe = regexp.MustCompile(`\[(S\d+(?:[ \t]*[-–—−~～][ \t]*S\d+)?(?:[ \t]*,[ \t]*S\d+(?:[ \t]*[-–—−~～][ \t]*S\d+)?)*)\]`)
	refDefLineRe     = regexp.MustCompile(`^ {0,3}\[([^\]\n]+)\]:[ \t]*<?([^\s>\n]+)>?(?:[ \t]+.*)?$`)
	refLinkUseRe     = regexp.MustCompile(`(!?)\[([^\]\n]+)\](?:\[([^\]\n]*)\])?`)
	headingLineRe    = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*)|[ \t]*)$`)
	sourcesHeadingRe = regexp.MustCompile(`(?i)^(sources|references|citations|bibliography|works cited)(\s*(&|and)\s*(sources|references|citations|further reading))?\s*:?$`)
)

// validateAndNormalizeURL returns a canonical public http(s) URL, or false.
func validateAndNormalizeURL(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.User != nil || u.Opaque != "" {
		return "", false
	}
	rawHost := strings.ToLower(u.Hostname())
	host := strings.TrimSuffix(rawHost, ".")
	if strings.Contains(rawHost, "..") || !isPublicDNSName(host) {
		return "", false
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return "", false
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
		return "", false
	}
	port := u.Port()
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", false
		}
	}
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	var kept []string
	for _, pair := range strings.Split(u.RawQuery, "&") {
		if pair == "" {
			continue
		}
		key, _, _ := strings.Cut(pair, "=")
		if decoded, err := url.QueryUnescape(key); err == nil {
			key = decoded
		}
		lk := strings.ToLower(key)
		if strings.HasPrefix(lk, "utm_") || lk == "fbclid" || lk == "gclid" || lk == "mc_cid" || lk == "mc_eid" || lk == "ref" || lk == "ref_src" {
			continue
		}
		kept = append(kept, pair)
	}
	u.Scheme, u.Host, u.RawQuery = scheme, host, strings.Join(kept, "&")
	u.Fragment, u.RawFragment = "", ""
	return u.String(), true
}

// isPublicDNSName reports whether host is a multi-label DNS name with an
// alphabetic or punycode TLD (rejecting single-label and numeric IP forms).
func isPublicDNSName(host string) bool {
	labels := strings.Split(host, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if !dnsLabelRe.MatchString(l) {
			return false
		}
	}
	tld := labels[len(labels)-1]
	return tldAlphaRe.MatchString(tld) || tldPunycodeRe.MatchString(tld)
}

func canonicalSourceKey(canonicalURL string) string {
	u, err := url.Parse(strings.TrimSpace(canonicalURL))
	if err != nil {
		return canonicalURL
	}
	if strings.EqualFold(u.Scheme, "http") || strings.EqualFold(u.Scheme, "https") {
		u.Scheme = "https"
	}
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

const (
	groundingRedirectHost    = "vertexaisearch.cloud.google.com"
	groundingRedirectPrefix  = "/grounding-api-redirect/"
	groundingRedirectTimeout = 4 * time.Second
	maxRedirectConcurrency   = 8
	maxDistinctRedirects     = 128
	redirectResolveTimeout   = 15 * time.Second
)

var defaultGroundingRedirectClient = &http.Client{
	Timeout:       groundingRedirectTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

var sharedRedirectHTTPClient = defaultGroundingRedirectClient

func isGroundingRedirectURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil || u.Opaque != "" {
		return false
	}
	if !strings.EqualFold(u.Hostname(), groundingRedirectHost) {
		return false
	}
	if port := u.Port(); port != "" && port != "443" {
		return false
	}
	return strings.HasPrefix(u.Path, groundingRedirectPrefix)
}

func isRedirectStatus(code int) bool {
	return code == http.StatusMovedPermanently || code == http.StatusFound || code == http.StatusSeeOther ||
		code == http.StatusTemporaryRedirect || code == http.StatusPermanentRedirect
}

func resolveGroundingRedirect(ctx context.Context, client *http.Client, rawURL string) (string, bool) {
	if !isGroundingRedirectURL(rawURL) {
		return "", false
	}
	safeClient := defaultGroundingRedirectClient
	if client != nil {
		cp := *client
		cp.CheckRedirect = defaultGroundingRedirectClient.CheckRedirect
		if cp.Timeout <= 0 {
			cp.Timeout = groundingRedirectTimeout
		}
		safeClient = &cp
	}
	target := strings.TrimSpace(rawURL)
	probe := func(method string) (int, string, *url.URL, error) {
		req, err := http.NewRequestWithContext(ctx, method, target, nil)
		if err != nil {
			return 0, "", nil, err
		}
		resp, err := safeClient.Do(req)
		if err != nil {
			return 0, "", nil, err
		}
		resp.Body.Close()
		return resp.StatusCode, strings.TrimSpace(resp.Header.Get("Location")), req.URL, nil
	}
	status, loc, reqURL, err := probe(http.MethodHead)
	if err != nil {
		return "", false
	}
	if status == http.StatusMethodNotAllowed || (loc == "" && status >= 200 && status < 500 && !isRedirectStatus(status)) {
		if status, loc, reqURL, err = probe(http.MethodGet); err != nil {
			return "", false
		}
	}
	if !isRedirectStatus(status) || loc == "" || reqURL == nil {
		return "", false
	}
	resolved, err := reqURL.Parse(loc)
	if err != nil {
		return "", false
	}
	return validateAndNormalizeURL(resolved.String())
}

func defaultGroundingRedirectResolver(ctx context.Context, rawURL string) (string, bool) {
	return resolveGroundingRedirect(ctx, sharedRedirectHTTPClient, rawURL)
}

// resolveMarkdownRedirects resolves vertexaisearch grounding redirects in
// Markdown concurrently and strips tracking query parameters in-place.
func resolveMarkdownRedirects(ctx context.Context, text string, resolve func(context.Context, string) (string, bool)) string {
	if text == "" {
		return text
	}
	if resolve == nil {
		resolve = defaultGroundingRedirectResolver
	}
	var distinct []string
	seen := map[string]bool{}
	foundURL := false
	scanMarkdownURLs(text, func(m markdownURLMatch) string {
		foundURL = true
		if isGroundingRedirectURL(m.rawURL) && !seen[m.rawURL] && len(distinct) < maxDistinctRedirects {
			seen[m.rawURL] = true
			distinct = append(distinct, m.rawURL)
		}
		return m.rawToken
	})
	if !foundURL {
		return text
	}
	var resolved map[string]string
	if len(distinct) > 0 {
		if ctx == nil {
			ctx = context.Background()
		}
		resolveCtx, cancel := context.WithTimeout(ctx, redirectResolveTimeout)
		defer cancel()
		resolved = make(map[string]string, len(distinct))
		var mu sync.Mutex
		jobs := make(chan string, len(distinct))
		for _, u := range distinct {
			jobs <- u
		}
		close(jobs)
		var wg sync.WaitGroup
		workers := min(maxRedirectConcurrency, len(distinct))
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func() {
				defer wg.Done()
				for u := range jobs {
					if resolveCtx.Err() != nil {
						return
					}
					if canonical, ok := resolve(resolveCtx, u); ok && canonical != "" {
						mu.Lock()
						resolved[u] = canonical
						mu.Unlock()
					}
				}
			}()
		}
		wg.Wait()
	}
	return scanMarkdownURLs(text, func(m markdownURLMatch) string {
		newURL := resolved[m.rawURL]
		if newURL == "" {
			if cleaned, ok := validateAndNormalizeURL(m.rawURL); ok {
				newURL = cleaned
			}
		}
		if m.isLink {
			prefix := ""
			if m.isImage {
				prefix = "!"
			}
			if newURL == "" || newURL == m.rawURL {
				return prefix + m.rawToken
			}
			return prefix + "[" + m.linkText + "](" + formatInlineLinkDest(newURL) + ")"
		}
		if newURL == "" || newURL == m.rawURL {
			return m.rawToken
		}
		if m.prefix == "<" {
			return "<" + newURL + ">"
		}
		return newURL + m.suffix
	})
}

func formatInlineLinkDest(u string) string {
	if strings.ContainsAny(u, "() \t\n") {
		return "<" + u + ">"
	}
	return u
}

type markdownURLMatch struct {
	start, end int
	isLink     bool
	isImage    bool
	linkText   string
	rawURL     string
	rawToken   string
	prefix     string
	suffix     string
	isWWW      bool
}

type codeSpan struct {
	start, end int
	isFence    bool
}

func normalizeLineEndings(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

func hasHTTPPrefix(s string) bool {
	return len(s) >= 7 && (strings.EqualFold(s[:7], "http://") || (len(s) >= 8 && strings.EqualFold(s[:8], "https://")))
}

func isEscapedAt(s string, i int) bool {
	n := 0
	for j := i - 1; j >= 0 && s[j] == '\\'; j-- {
		n++
	}
	return n%2 == 1
}

func fenceHeader(line string) (ch byte, length int, ok bool) {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	if i >= len(line) || (line[i] != '`' && line[i] != '~') {
		return 0, 0, false
	}
	ch = line[i]
	j := i
	for j < len(line) && line[j] == ch {
		j++
	}
	if j-i < 3 || (ch == '`' && strings.IndexByte(line[j:], '`') >= 0) {
		return 0, 0, false
	}
	return ch, j - i, true
}

func isFenceClose(line string, fenceChar byte, fenceLen int) bool {
	i := 0
	for i < len(line) && i < 3 && line[i] == ' ' {
		i++
	}
	j := i
	for j < len(line) && line[j] == fenceChar {
		j++
	}
	return j-i >= fenceLen && strings.Trim(line[j:], " \t") == ""
}

// findCodeSpans returns sorted, non-overlapping fenced code blocks and inline
// backtick code spans (bounded by top-level fences) in O(N) time.
func findCodeSpans(s string) (spans []codeSpan, unclosedFence byte, unclosedLen int) {
	var fenceChar byte
	fenceLen, gapStart := 0, 0
	for lineStart := 0; lineStart < len(s); {
		lineEnd := len(s)
		if eol := strings.IndexByte(s[lineStart:], '\n'); eol >= 0 {
			lineEnd = lineStart + eol + 1
		}
		line := strings.TrimSuffix(s[lineStart:lineEnd], "\n")
		if fenceChar != 0 {
			spans[len(spans)-1].end = lineEnd
			if isFenceClose(line, fenceChar, fenceLen) {
				fenceChar, fenceLen = 0, 0
				gapStart = lineEnd
			}
		} else if ch, length, ok := fenceHeader(line); ok {
			spans = appendInlineCodeSpans(spans, s, gapStart, lineStart)
			spans = append(spans, codeSpan{start: lineStart, end: lineEnd, isFence: true})
			fenceChar, fenceLen = ch, length
		}
		lineStart = lineEnd
	}
	if fenceChar != 0 {
		return spans, fenceChar, fenceLen
	}
	spans = appendInlineCodeSpans(spans, s, gapStart, len(s))
	return spans, 0, 0
}

func appendInlineCodeSpans(spans []codeSpan, s string, from, to int) []codeSpan {
	if from >= to || strings.IndexByte(s[from:to], '`') < 0 {
		return spans
	}
	type run struct{ start, length int }
	var runs []run
	runsByLen := map[int][]int{}
	backslashes := 0
	for i := from; i < to; {
		if s[i] == '\\' {
			backslashes++
			i++
			continue
		}
		escaped := backslashes%2 == 1
		backslashes = 0
		if s[i] != '`' {
			i++
			continue
		}
		j := i
		for j < to && s[j] == '`' {
			j++
		}
		if !escaped {
			runs = append(runs, run{i, j - i})
		}
		runsByLen[j-i] = append(runsByLen[j-i], i)
		i = j
	}
	head := make(map[int]int, len(runsByLen))
	cursor := from
	for _, r := range runs {
		if r.start < cursor {
			continue
		}
		pos := runsByLen[r.length]
		h := head[r.length]
		for h < len(pos) && pos[h] <= r.start {
			h++
		}
		head[r.length] = h
		if h < len(pos) {
			closeEnd := pos[h] + r.length
			spans = append(spans, codeSpan{start: r.start, end: closeEnd})
			cursor = closeEnd
		}
	}
	return spans
}

func forEachLineWithCode(s string, spans []codeSpan, fn func(line string, inCode bool)) {
	spIdx := 0
	for pos := 0; pos < len(s); {
		lineEnd := len(s)
		if eol := strings.IndexByte(s[pos:], '\n'); eol >= 0 {
			lineEnd = pos + eol + 1
		}
		for spIdx < len(spans) && spans[spIdx].end <= pos {
			spIdx++
		}
		inCode := spIdx < len(spans) && spans[spIdx].start <= pos && pos < spans[spIdx].end
		fn(strings.TrimSuffix(s[pos:lineEnd], "\n"), inCode)
		pos = lineEnd
	}
}

func transformOutsideCode(s string, fn func(string) string) string {
	s = normalizeLineEndings(s)
	spans, _, _ := findCodeSpans(s)
	var out strings.Builder
	pos := 0
	for _, sp := range spans {
		if sp.start > pos {
			out.WriteString(fn(s[pos:sp.start]))
		}
		out.WriteString(s[sp.start:sp.end])
		pos = sp.end
	}
	if pos < len(s) {
		out.WriteString(fn(s[pos:]))
	}
	return out.String()
}

func scanMarkdownURLs(text string, fn func(markdownURLMatch) string) string {
	return scanMarkdownURLsMode(text, nil, false, fn)
}

func scanMarkdownURLsStrip(text string, fn func(markdownURLMatch) string) string {
	return scanMarkdownURLsMode(text, nil, true, fn)
}

type linkBracketMatch struct {
	close     int
	destLimit int
}

type destParenTarget struct {
	stop   int
	closed bool
}

type destParenIndex struct {
	parenTarget   map[int]destParenTarget
	runTarget     map[int]destParenTarget
	afterRunClose map[int]int
}

func pairLinkBrackets(text string, from, to int, inlineSpans []codeSpan) map[int]linkBracketMatch {
	if strings.IndexByte(text[from:to], '[') < 0 {
		return nil
	}
	var stack []int
	var pairs map[int]linkBracketMatch
	spIdx, backslashes := 0, 0
	for i := from; i < to; {
		if spIdx < len(inlineSpans) && i == inlineSpans[spIdx].start {
			i = inlineSpans[spIdx].end
			spIdx++
			backslashes = 0
			continue
		}
		if text[i] == '\\' {
			backslashes++
			i++
			continue
		}
		escaped := backslashes%2 == 1
		backslashes = 0
		if !escaped {
			if text[i] == '[' {
				stack = append(stack, i)
			} else if text[i] == ']' && len(stack) > 0 {
				openIdx := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				destLimit := to
				if spIdx < len(inlineSpans) {
					destLimit = inlineSpans[spIdx].start
				}
				if i+1 < destLimit && text[i+1] == '(' {
					if pairs == nil {
						pairs = map[int]linkBracketMatch{}
					}
					pairs[openIdx] = linkBracketMatch{close: i, destLimit: destLimit}
				}
			}
		}
		i++
	}
	return pairs
}

func buildDestParenIndex(text string, from, to int, inlineSpans []codeSpan) *destParenIndex {
	idx := &destParenIndex{
		parenTarget:   make(map[int]destParenTarget),
		runTarget:     make(map[int]destParenTarget),
		afterRunClose: make(map[int]int),
	}
	spIdx := 0
	var stack []int
	for i := from; i < to; {
		if spIdx < len(inlineSpans) && i == inlineSpans[spIdx].start {
			i = inlineSpans[spIdx].end
			spIdx++
			continue
		}
		segEnd := to
		if spIdx < len(inlineSpans) {
			segEnd = inlineSpans[spIdx].start
		}
		for i < segEnd {
			if text[i] <= ' ' || text[i] == 0x7f {
				i++
				continue
			}
			runStart := i
			stack = stack[:0]
			firstUnmatched := -1
			for i < segEnd && text[i] > ' ' && text[i] != 0x7f {
				if text[i] == '\\' && i+1 < segEnd {
					i += 2
					continue
				}
				if text[i] == '(' {
					stack = append(stack, i)
				} else if text[i] == ')' {
					if len(stack) > 0 {
						openPos := stack[len(stack)-1]
						stack = stack[:len(stack)-1]
						idx.parenTarget[openPos] = destParenTarget{stop: i, closed: true}
					} else if firstUnmatched < 0 {
						firstUnmatched = i
					}
				}
				i++
			}
			runEnd := i
			if firstUnmatched >= 0 {
				idx.runTarget[runStart] = destParenTarget{stop: firstUnmatched, closed: true}
			} else {
				idx.runTarget[runStart] = destParenTarget{stop: runEnd, closed: false}
			}
			for _, openPos := range stack {
				idx.parenTarget[openPos] = destParenTarget{stop: runEnd, closed: false}
			}
		}
	}
	return idx
}

// scanMarkdownURLsMode performs a single O(N) pass over normalized text,
// skipping fenced code blocks and inline backtick code spans while invoking
// onSegment on non-URL slices and fn on URL/link matches so spans tile text.
func scanMarkdownURLsMode(text string, onSegment func(string) string, stripNonHTTP bool, fn func(markdownURLMatch) string) string {
	text = normalizeLineEndings(text)
	spans, _, _ := findCodeSpans(text)
	var out strings.Builder
	emitSeg := func(start, end int) {
		if end <= start {
			return
		}
		if onSegment != nil {
			out.WriteString(onSegment(text[start:end]))
		} else {
			out.WriteString(text[start:end])
		}
	}
	scanGap := func(gapStart, gapEnd int, inlineSpans []codeSpan) {
		pairs := pairLinkBrackets(text, gapStart, gapEnd, inlineSpans)
		var destIdx *destParenIndex
		if len(pairs) > 0 {
			destIdx = buildDestParenIndex(text, gapStart, gapEnd, inlineSpans)
		}
		segStart, spIdx := gapStart, 0
		for i := gapStart; i < gapEnd; {
			if spIdx < len(inlineSpans) && i == inlineSpans[spIdx].start {
				emitSeg(segStart, inlineSpans[spIdx].start)
				emitSeg(inlineSpans[spIdx].start, inlineSpans[spIdx].end)
				segStart, i = inlineSpans[spIdx].end, inlineSpans[spIdx].end
				spIdx++
				continue
			}
			inlineLimit := gapEnd
			if spIdx < len(inlineSpans) {
				inlineLimit = inlineSpans[spIdx].start
			}
			var (
				m   markdownURLMatch
				end int
				ok  bool
			)
			switch {
			case (text[i] == '[' || (text[i] == '!' && i+1 < gapEnd && text[i+1] == '[')) && !isEscapedAt(text, i):
				lb := i
				if text[i] == '!' {
					lb++
				}
				if match, hasClose := pairs[lb]; hasClose {
					m, end, ok = parseInlineLink(text[:match.destLimit], i, match.close, stripNonHTTP, destIdx)
				}
			case text[i] == '<' && !isEscapedAt(text, i):
				m, end, ok = parseAngleAutolink(text[:inlineLimit], i, stripNonHTTP)
			case (text[i] == 'h' || text[i] == 'H') && hasHTTPPrefix(text[i:inlineLimit]):
				m, end, ok = parseBareHTTPURL(text[:inlineLimit], i)
			case stripNonHTTP:
				m, end, ok = parseExtraBareTarget(text[:inlineLimit], i)
			}
			if ok {
				emitSeg(segStart, m.start)
				out.WriteString(fn(m))
				segStart, i = end, end
				for spIdx < len(inlineSpans) && inlineSpans[spIdx].start < end {
					spIdx++
				}
				continue
			}
			i++
		}
		emitSeg(segStart, gapEnd)
	}

	gapStart, inlineStart := 0, 0
	for i, sp := range spans {
		if !sp.isFence {
			continue
		}
		if sp.start > gapStart {
			scanGap(gapStart, sp.start, spans[inlineStart:i])
		}
		emitSeg(sp.start, sp.end)
		gapStart, inlineStart = sp.end, i+1
	}
	if gapStart < len(text) {
		scanGap(gapStart, len(text), spans[inlineStart:])
	}
	return out.String()
}

func parseInlineLink(text string, start, closeBracket int, stripNonHTTP bool, destIdx *destParenIndex) (markdownURLMatch, int, bool) {
	isImage := text[start] == '!'
	lb := start
	if isImage {
		lb++
	}
	if closeBracket+1 >= len(text) || text[closeBracket+1] != '(' {
		return markdownURLMatch{}, 0, false
	}
	label := text[lb+1 : closeBracket]
	p := skipWS(text, closeBracket+2)
	if p >= len(text) {
		return markdownURLMatch{}, 0, false
	}
	var dest string
	skipTitleCheck := false
	if text[p] == '<' {
		q := p + 1
		for q < len(text) && text[q] != '>' && text[q] != '<' && text[q] != '\n' {
			if text[q] == '\\' && q+1 < len(text) {
				q += 2
				continue
			}
			q++
		}
		if q >= len(text) || text[q] != '>' {
			return markdownURLMatch{}, 0, false
		}
		dest, p = text[p+1:q], q+1
	} else {
		var target destParenTarget
		if destIdx != nil {
			if p == closeBracket+2 {
				target = destIdx.parenTarget[closeBracket+1]
			} else {
				target = destIdx.runTarget[p]
			}
			if target.stop < p {
				target = destParenTarget{stop: p, closed: false}
			}
			dest, p = text[p:target.stop], target.stop
			skipTitleCheck = target.closed
		} else {
			q, parenDepth := p, 0
			for q < len(text) && text[q] > ' ' && text[q] != 0x7f {
				if text[q] == '\\' && q+1 < len(text) {
					q += 2
					continue
				}
				if text[q] == '(' {
					parenDepth++
				} else if text[q] == ')' {
					if parenDepth == 0 {
						break
					}
					parenDepth--
				}
				q++
			}
			dest, p = text[p:q], q
		}
	}
	if !skipTitleCheck {
		if destIdx != nil {
			if closePos, cached := destIdx.afterRunClose[p]; cached {
				if closePos < 0 {
					return markdownURLMatch{}, 0, false
				}
				p = closePos
			} else {
				runEnd := p
				p = skipWS(text, p)
				if p < len(text) && (text[p] == '"' || text[p] == '\'' || text[p] == '(') {
					closer := text[p]
					if closer == '(' {
						closer = ')'
					}
					for p++; p < len(text) && text[p] != closer; p++ {
						if text[p] == '\\' && p+1 < len(text) {
							p++
						}
					}
					if p >= len(text) {
						destIdx.afterRunClose[runEnd] = -1
						return markdownURLMatch{}, 0, false
					}
					p = skipWS(text, p+1)
				}
				if p >= len(text) || text[p] != ')' {
					destIdx.afterRunClose[runEnd] = -1
					return markdownURLMatch{}, 0, false
				}
				destIdx.afterRunClose[runEnd] = p
			}
		} else {
			p = skipWS(text, p)
			if p < len(text) && (text[p] == '"' || text[p] == '\'' || text[p] == '(') {
				closer := text[p]
				if closer == '(' {
					closer = ')'
				}
				for p++; p < len(text) && text[p] != closer; p++ {
					if text[p] == '\\' && p+1 < len(text) {
						p++
					}
				}
				if p >= len(text) {
					return markdownURLMatch{}, 0, false
				}
				p = skipWS(text, p+1)
			}
			if p >= len(text) || text[p] != ')' {
				return markdownURLMatch{}, 0, false
			}
		}
	}
	end := p + 1
	dest = strings.TrimSpace(dest)
	if !stripNonHTTP && !hasHTTPPrefix(dest) {
		return markdownURLMatch{}, 0, false
	}
	return markdownURLMatch{start: start, end: end, isLink: true, isImage: isImage, linkText: label, rawURL: dest, rawToken: text[lb:end]}, end, true
}

func skipWS(s string, i int) int {
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n') {
		i++
	}
	return i
}

func parseAngleAutolink(text string, start int, stripNonHTTP bool) (markdownURLMatch, int, bool) {
	q := start + 1
	for q < len(text) && text[q] != '>' {
		if text[q] <= ' ' || text[q] == '<' {
			return markdownURLMatch{}, 0, false
		}
		q++
	}
	if q >= len(text) || q == start+1 {
		return markdownURLMatch{}, 0, false
	}
	inner := text[start+1 : q]
	if !hasHTTPPrefix(inner) && (!stripNonHTTP || (!hasAnyScheme(inner) && !isSimpleEmail(inner))) {
		return markdownURLMatch{}, 0, false
	}
	return markdownURLMatch{start: start, end: q + 1, rawURL: inner, rawToken: text[start : q+1], prefix: "<"}, q + 1, true
}

func hasAnyScheme(s string) bool {
	colon := strings.IndexByte(s, ':')
	if colon <= 1 {
		return false
	}
	for i := 0; i < colon; i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (i > 0 && ((c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'))) {
			return false
		}
	}
	return true
}

func parseBareHTTPURL(text string, start int) (markdownURLMatch, int, bool) {
	if start > 0 && isAlphaNum(text[start-1]) {
		return markdownURLMatch{}, 0, false
	}
	schemeLen := 7
	if len(text[start:]) >= 8 && strings.EqualFold(text[start:start+8], "https://") {
		schemeLen = 8
	}
	end := scanBareTokenEnd(text, start+schemeLen)
	raw := text[start:end]
	if trimmed := trimTrailingURLPunct(raw); len(trimmed) > schemeLen {
		return markdownURLMatch{start: start, end: end, rawURL: trimmed, rawToken: raw, suffix: raw[len(trimmed):]}, end, true
	}
	return markdownURLMatch{}, 0, false
}

func parseExtraBareTarget(text string, i int) (markdownURLMatch, int, bool) {
	for _, pfx := range []string{"ftp://", "mailto:", "xmpp:"} {
		if len(text)-i > len(pfx) && strings.EqualFold(text[i:i+len(pfx)], pfx) {
			if i > 0 && isAlphaNum(text[i-1]) {
				return markdownURLMatch{}, 0, false
			}
			end := scanBareTokenEnd(text, i+len(pfx))
			raw := text[i:end]
			if trimmed := trimTrailingURLPunct(raw); len(trimmed) > len(pfx) {
				return markdownURLMatch{start: i, end: end, rawURL: trimmed, rawToken: raw, suffix: raw[len(trimmed):]}, end, true
			}
		}
	}
	if len(text)-i > 4 && strings.EqualFold(text[i:i+4], "www.") && (i == 0 || (!isAlphaNum(text[i-1]) && text[i-1] != '.' && text[i-1] != '@' && text[i-1] != '/')) {
		end := scanBareTokenEnd(text, i+4)
		raw := text[i:end]
		if trimmed := trimTrailingURLPunct(raw); len(trimmed) > 4 && strings.Contains(trimmed[4:], ".") {
			return markdownURLMatch{start: i, end: end, rawURL: trimmed, rawToken: raw, suffix: raw[len(trimmed):], isWWW: true}, end, true
		}
	}
	if isEmailLocalChar(text[i]) && (i == 0 || (!isEmailLocalChar(text[i-1]) && text[i-1] != '@')) {
		j := i
		for j < len(text) && isEmailLocalChar(text[j]) {
			j++
		}
		if j > i && j+1 < len(text) && text[j] == '@' {
			k := j + 1
			for k < len(text) && (isAlphaNum(text[k]) || text[k] == '.' || text[k] == '-') {
				k++
			}
			raw := text[i:k]
			if trimmed := strings.TrimRight(raw, ".-"); isSimpleEmail(trimmed) {
				return markdownURLMatch{start: i, end: k, rawURL: trimmed, rawToken: raw, suffix: raw[len(trimmed):]}, k, true
			}
		}
	}
	return markdownURLMatch{}, 0, false
}

func scanBareTokenEnd(text string, i int) int {
	for i < len(text) && text[i] > ' ' && text[i] != 0x7f && text[i] != '<' && text[i] != '>' && text[i] != '"' && text[i] != '\'' && text[i] != '|' {
		i++
	}
	return i
}

func trimTrailingURLPunct(s string) string {
	openP, closeP := strings.Count(s, "("), strings.Count(s, ")")
	openB, closeB := strings.Count(s, "["), strings.Count(s, "]")
	for len(s) > 0 {
		switch s[len(s)-1] {
		case '.', ',', ';', ':', '!', '?', '*', '_', '~', '\'', '"':
			s = s[:len(s)-1]
		case ')':
			if openP < closeP {
				closeP--
				s = s[:len(s)-1]
			} else {
				return s
			}
		case ']':
			if openB < closeB {
				closeB--
				s = s[:len(s)-1]
			} else {
				return s
			}
		default:
			return s
		}
	}
	return s
}

func isAlphaNum(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func isEmailLocalChar(b byte) bool {
	return isAlphaNum(b) || b == '.' || b == '_' || b == '%' || b == '+' || b == '-'
}

func isSimpleEmail(s string) bool {
	local, host, ok := strings.Cut(s, "@")
	if !ok || local == "" || host == "" || strings.Contains(host, "@") {
		return false
	}
	dot := strings.LastIndexByte(host, '.')
	return dot > 0 && dot < len(host)-2
}

func appendUnique(list []string, v string) []string {
	if slices.Contains(list, v) {
		return list
	}
	return append(list, v)
}

func researchSourceIndex(sources *[]ResearchSource, byKey map[string]int, canonical, title, family string) string {
	key := canonicalSourceKey(canonical)
	if idx, ok := byKey[key]; ok {
		s := &(*sources)[idx]
		if strings.HasPrefix(s.URL, "http://") && strings.HasPrefix(canonical, "https://") {
			s.URL = canonical
		}
		if s.Title == "" {
			s.Title = strings.TrimSpace(title)
		}
		if family != "" {
			s.OriginFamilies = appendUnique(s.OriginFamilies, family)
		}
		return s.ID
	}
	s := ResearchSource{ID: "S" + strconv.Itoa(len(*sources)+1), URL: canonical, Title: strings.TrimSpace(title)}
	if family != "" {
		s.OriginFamilies = []string{family}
	}
	byKey[key] = len(*sources)
	*sources = append(*sources, s)
	return s.ID
}

func resolveReferenceLinks(text string) string {
	text = normalizeLineEndings(text)
	spans, _, _ := findCodeSpans(text)
	refDefs := map[string]string{}
	var kept []string
	forEachLineWithCode(text, spans, func(line string, inCode bool) {
		if !inCode {
			if m := refDefLineRe.FindStringSubmatch(line); m != nil {
				key := strings.ToLower(strings.Join(strings.Fields(m[1]), " "))
				if _, exists := refDefs[key]; !exists {
					refDefs[key] = m[2]
				}
				return
			}
		}
		kept = append(kept, line)
	})
	if len(refDefs) == 0 {
		return text
	}
	return transformOutsideCode(strings.Join(kept, "\n"), func(seg string) string {
		var b strings.Builder
		last := 0
		for _, loc := range refLinkUseRe.FindAllStringSubmatchIndex(seg, -1) {
			start, end := loc[0], loc[1]
			if start < last || isEscapedAt(seg, start) || (end < len(seg) && (seg[end] == '(' || seg[end] == ':')) {
				continue
			}
			label := seg[loc[4]:loc[5]]
			refKey := label
			if loc[6] >= 0 && loc[7] > loc[6] {
				refKey = seg[loc[6]:loc[7]]
			}
			dest, ok := refDefs[strings.ToLower(strings.Join(strings.Fields(refKey), " "))]
			if !ok {
				continue
			}
			b.WriteString(seg[last:start])
			b.WriteString(seg[loc[2]:loc[3]] + "[" + label + "](" + formatInlineLinkDest(dest) + ")")
			last = end
		}
		b.WriteString(seg[last:])
		return b.String()
	})
}

// indexMarkdownSources extracts Markdown links and bare URLs across discovery
// memos and verification errata, validates and deduplicates them, assigns
// provisional [S1..SN] IDs, and rewrites all URLs into [S#] markers.
func indexMarkdownSources(memos []discoveredBrief, errata, auditor string) ([]ResearchSource, []discoveredBrief, string) {
	var sources []ResearchSource
	byKey := map[string]int{}
	rewrite := func(text, family string) string {
		text = resolveReferenceLinks(text)
		text = transformOutsideCode(text, func(seg string) string {
			return sourceCitationRe.ReplaceAllStringFunc(seg, func(tok string) string {
				return "(ref " + strings.Join(strings.Fields(tok[1:len(tok)-1]), " ") + ")"
			})
		})
		return scanMarkdownURLsStrip(text, func(m markdownURLMatch) string {
			if m.isLink {
				label := strings.TrimSpace(stripRawURLsOpt(m.linkText, true))
				canonical, ok := validateAndNormalizeURL(m.rawURL)
				if !ok {
					return label
				}
				id := researchSourceIndex(&sources, byKey, canonical, label, family)
				if label == "" || label == "["+id+"]" {
					return "[" + id + "]"
				}
				return label + " [" + id + "]"
			}
			raw := m.rawURL
			if m.isWWW {
				raw = "https://" + raw
			}
			canonical, ok := validateAndNormalizeURL(raw)
			if !ok {
				if m.prefix == "<" {
					return ""
				}
				return m.suffix
			}
			id := researchSourceIndex(&sources, byKey, canonical, "", family)
			if m.prefix == "<" {
				return "[" + id + "]"
			}
			return "[" + id + "]" + m.suffix
		})
	}
	indexedMemos := make([]discoveredBrief, len(memos))
	for i, m := range memos {
		indexedMemos[i] = discoveredBrief{Family: m.Family, Model: m.Model, Lens: m.Lens, Brief: rewrite(m.Brief, m.Family)}
	}
	return sources, indexedMemos, rewrite(errata, auditor)
}

func stripRawURLsOpt(s string, keepWWW bool) string {
	return scanMarkdownURLsStrip(s, func(m markdownURLMatch) string {
		if m.isLink {
			return strings.TrimSpace(stripRawURLsOpt(m.linkText, keepWWW))
		}
		if keepWWW && m.isWWW {
			return m.rawToken
		}
		if m.prefix == "<" {
			return ""
		}
		return m.suffix
	})
}

func stripSourcesSection(markdown string) (string, bool) {
	markdown = normalizeLineEndings(markdown)
	spans, _, _ := findCodeSpans(markdown)
	var kept []string
	removed, inSection, secLevel := false, false, 0
	forEachLineWithCode(markdown, spans, func(line string, inCode bool) {
		if !inCode {
			if hm := headingLineRe.FindStringSubmatch(line); hm != nil {
				level := len(hm[1])
				title := strings.TrimSpace(strings.TrimRight(hm[2], "# \t"))
				if inSection && level <= secLevel {
					inSection = false
				}
				if !inSection && sourcesHeadingRe.MatchString(title) {
					inSection, secLevel, removed = true, level, true
					return
				}
			}
		}
		if !inSection {
			kept = append(kept, line)
		}
	})
	return strings.TrimRight(strings.Join(kept, "\n"), " \t\n"), removed
}

func closeOpenFence(md string) string {
	md = normalizeLineEndings(md)
	_, ch, length := findCodeSpans(md)
	if ch == 0 {
		return md
	}
	if !strings.HasSuffix(md, "\n") {
		md += "\n"
	}
	return md + strings.Repeat(string(ch), max(length, 3)) + "\n"
}

func renderSourcesMarkdown(sources []ResearchSource) string {
	if len(sources) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Sources\n\n")
	for _, s := range sources {
		title := strings.Join(strings.Fields(stripRawURLsOpt(s.Title, false)), " ")
		if title == "" {
			title = s.URL
		}
		fmt.Fprintf(&b, "- %s: [%s](%s)\n", s.ID, escapeLinkText(title), formatInlineLinkDest(s.URL))
	}
	return b.String()
}

func escapeLinkText(s string) string {
	return strings.NewReplacer(`\`, `\\`, "[", "(", "]", ")", "<", "&lt;", ">", "&gt;", "\n", " ").Replace(s)
}

var (
	verificationTargetsTitleRe = regexp.MustCompile(`(?i)^verification targets\s*:?$`)
	verdictImpactTitleRe       = regexp.MustCompile(`(?i)^verdict impact\s*:?$`)
	verificationErrataTitleRe  = regexp.MustCompile(`(?i)^verification errata\s*:?$`)
	cleanPassRe                = regexp.MustCompile(`(?is)^[\s>*_\-•]*no material corrections or omissions found[\s.*_]*$`)
	citationLeadRe             = regexp.MustCompile(`(?i)^[\s>*_\-•]*(see|per|sources?|cf\.?)\b:?`)
	citationTokenRe            = regexp.MustCompile(`\[S\d+\]|https?://[^\s>]+|\band\b`)
	emptyFindingRe             = regexp.MustCompile(`(?i)^[\s>*_\-•]*(none|n/a|nothing|nil)( (found|identified|noted|to report))?[\s.*_]*$`)
)

// trimBlankLines drops leading blank lines and trailing whitespace while
// preserving the significant indentation of the first content line.
func trimBlankLines(s string) string {
	for {
		i := strings.IndexByte(s, '\n')
		if i < 0 || strings.TrimSpace(s[:i]) != "" {
			break
		}
		s = s[i+1:]
	}
	return strings.TrimRight(s, " \t\r\n")
}

// headingOutsideCode reports the level and title of a Markdown heading line.
func headingOutsideCode(line string, inCode bool) (level int, title string, ok bool) {
	if inCode {
		return 0, "", false
	}
	hm := headingLineRe.FindStringSubmatch(line)
	if hm == nil {
		return 0, "", false
	}
	return len(hm[1]), strings.TrimSpace(strings.TrimRight(hm[2], "# \t")), true
}

// extractAndStripVerificationTargets removes the fence-aware
// "## Verification Targets" section from md and returns the cleaned body and
// the section text (without its heading).
func extractAndStripVerificationTargets(md string) (body string, targets string) {
	md = normalizeLineEndings(md)
	spans, _, _ := findCodeSpans(md)
	var kept, section []string
	inSection, secLevel := false, 0
	forEachLineWithCode(md, spans, func(line string, inCode bool) {
		if level, title, ok := headingOutsideCode(line, inCode); ok {
			if inSection && level <= secLevel {
				inSection = false
			}
			if !inSection && verificationTargetsTitleRe.MatchString(title) {
				inSection, secLevel = true, level
				return
			}
		}
		if inSection {
			section = append(section, line)
		} else {
			kept = append(kept, line)
		}
	})
	return strings.TrimRight(strings.Join(kept, "\n"), " \t\n"), strings.TrimSpace(strings.Join(section, "\n"))
}

// trimAuditPreamble drops conversational text before the first
// "### Verdict Impact" heading (or, failing that, the first
// "## Verification Errata" or "### " heading).
func trimAuditPreamble(auditMD string) string {
	auditMD = normalizeLineEndings(auditMD)
	spans, _, _ := findCodeSpans(auditMD)
	offset, verdictAt, otherAt := 0, -1, -1
	forEachLineWithCode(auditMD, spans, func(line string, inCode bool) {
		if level, title, ok := headingOutsideCode(line, inCode); ok {
			switch {
			case level == 3 && verdictImpactTitleRe.MatchString(title) && verdictAt < 0:
				verdictAt = offset
			case ((level == 2 && verificationErrataTitleRe.MatchString(title)) || level == 3) && otherAt < 0:
				otherAt = offset
			}
		}
		offset += len(line) + 1
	})
	start := verdictAt
	if start < 0 {
		start = otherAt
	}
	if start < 0 {
		return strings.TrimSpace(auditMD)
	}
	return strings.TrimSpace(auditMD[start:])
}

// extractAuditSummary returns the "### Verdict Impact" body and whether the
// audit reports material findings.
func extractAuditSummary(auditMD string) (verdictImpact string, hasMaterialFindings bool) {
	auditMD = normalizeLineEndings(auditMD)
	spans, _, _ := findCodeSpans(auditMD)
	var section []string
	found, inSection, otherFindings := false, false, false
	forEachLineWithCode(auditMD, spans, func(line string, inCode bool) {
		if level, title, ok := headingOutsideCode(line, inCode); ok {
			if inSection && level <= 3 {
				inSection = false
			}
			if !found && level == 3 && verdictImpactTitleRe.MatchString(title) {
				found, inSection = true, true
				return
			}
			return
		}
		if inSection {
			section = append(section, line)
		} else if strings.TrimSpace(line) != "" && !emptyFindingRe.MatchString(line) {
			otherFindings = true
		}
	})
	if !found {
		return "", strings.TrimSpace(auditMD) != ""
	}
	verdictImpact = strings.TrimSpace(strings.Join(section, "\n"))
	// Only an explicit standalone clean-pass verdict with no substantive
	// content in the other sections is clean; anything else is preserved.
	if isStandaloneCleanPass(verdictImpact) && !otherFindings {
		return verdictImpact, false
	}
	return verdictImpact, true
}

// isStandaloneCleanPass reports whether a verdict is the clean-pass sentence
// optionally followed only by citation lines ("See ...", "Sources: ...").
func isStandaloneCleanPass(verdict string) bool {
	lines := strings.Split(strings.TrimSpace(verdict), "\n")
	if !cleanPassRe.MatchString(lines[0]) {
		return false
	}
	for _, line := range lines[1:] {
		if !isCitationOnlyLine(line) {
			return false
		}
	}
	return true
}

// isCitationOnlyLine reports whether a line is blank or consists solely of a
// citation lead-in ("See", "Sources:") followed by [S#] markers or links. Any
// other prose (e.g. "Per the vendor docs, quota is 100 [S3]") is substantive.
func isCitationOnlyLine(line string) bool {
	if strings.TrimSpace(line) == "" {
		return true
	}
	loc := citationLeadRe.FindStringIndex(line)
	if loc == nil {
		return false
	}
	// Only [S#] markers and bare URLs are citation tokens; Markdown link text
	// is prose and may carry a substantive claim, so it is never stripped.
	rest := citationTokenRe.ReplaceAllString(line[loc[1]:], "")
	return strings.Trim(rest, " \t,;:.()[]<>*_-•") == ""
}

// assembleResearchMarkdown deterministically merges the Stage 1 report and the
// optional Stage 2 delta audit into one Markdown report with unified
// [S1..SN] citations and a single Sources section.
func assembleResearchMarkdown(primaryMD, primaryFamily, auditMD, auditorFamily, auditorModel string, materiality ...string) (finalMD string, sources []ResearchSource) {
	primary, _ := stripSourcesSection(primaryMD)
	primary, _ = extractAndStripVerificationTargets(primary)
	primary = closeOpenFence(primary)
	audit := ""
	if strings.TrimSpace(auditMD) != "" {
		audit, _ = stripSourcesSection(auditMD)
		audit = trimAuditPreamble(audit)
		if first, rest, _ := strings.Cut(audit, "\n"); strings.HasPrefix(first, "##") && !strings.HasPrefix(first, "###") &&
			verificationErrataTitleRe.MatchString(strings.TrimSpace(strings.TrimLeft(first, "# \t"))) {
			audit = strings.TrimSpace(rest)
		}
		audit = closeOpenFence(audit)
	}
	ranAudit := strings.TrimSpace(audit) != ""
	sources, indexed, indexedAudit := indexMarkdownSources([]discoveredBrief{{Family: primaryFamily, Brief: primary}}, audit, auditorFamily)
	verdict, material, minor := "", false, false
	if ranAudit {
		verdict, _ = extractAuditSummary(indexedAudit)
		// Classify on the un-indexed text: indexing rewrites links to
		// "text [S#]", which would make citation-only lines look like prose.
		_, material = extractAuditSummary(audit)
		if len(materiality) > 0 {
			switch materiality[0] {
			case "clean_pass", "minor_qualification":
				material, minor = false, materiality[0] == "minor_qualification"
			case "material_correction", "verdict_reversal":
				material = true
			}
		}
	}
	var b strings.Builder
	if material {
		b.WriteString("> [!IMPORTANT]\n> **Independent verification found material corrections")
		if who := strings.Join(strings.Fields(auditorFamily+" "+auditorModel), " "); who != "" {
			b.WriteString(" (" + who + ")")
		}
		b.WriteString(":**\n>\n")
		if verdict == "" || cleanPassRe.MatchString(strings.SplitN(strings.TrimSpace(verdict), "\n", 2)[0]) {
			b.WriteString("> The audit's verdict summary is missing or inconsistent with its findings; see \"Independent Verification & Blind-Spot Audit\" below before relying on the recommendation.\n")
		} else {
			for _, line := range strings.Split(verdict, "\n") {
				if strings.TrimSpace(line) == "" {
					b.WriteString(">\n")
				} else {
					b.WriteString("> " + line + "\n")
				}
			}
		}
		b.WriteString("\n")
	}
	b.WriteString(trimBlankLines(indexed[0].Brief))
	if ranAudit {
		b.WriteString("\n\n## Independent Verification & Blind-Spot Audit\n\n")
		if material || minor {
			b.WriteString(strings.TrimSpace(indexedAudit))
		} else {
			b.WriteString("Independent cross-family verification found no material corrections or omissions.")
		}
	}
	if section := renderSourcesMarkdown(sources); section != "" {
		b.WriteString("\n\n" + section)
	}
	return trimBlankLines(b.String()) + "\n", sources
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " \t\n") + "\n\n[truncated]"
}
