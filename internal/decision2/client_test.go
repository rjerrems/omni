package decision2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestEvaluateWire(t *testing.T) {
	const key = "question_1-a"
	for _, tc := range []struct {
		name        string
		request     Request
		wantRequest string
		reply       string
		want        Answer
	}{
		{
			name: "noul",
			request: Request{Input: "evidence", Questions: map[string]Question{
				key: NoulQuestion("Same issue?", "same", "different"),
			}},
			wantRequest: `{"model":"gemini-decision-2","input":"evidence","questions":{"question_1-a":{"type":"noul","instructions":"Same issue?","criteria":{"true_description":"same","false_description":"different"}}}}`,
			reply:       `{"type":"noul","confidence":0.98,"noul":0.83}`,
			want:        Answer{Type: "noul", Confidence: 0.98, Noul: 0.83},
		},
		{
			name: "noul without criteria and zero probability",
			request: Request{Input: "", Questions: map[string]Question{
				key: NoulQuestion("Progress?", "", ""),
			}},
			wantRequest: `{"model":"gemini-decision-2","input":"","questions":{"question_1-a":{"type":"noul","instructions":"Progress?"}}}`,
			reply:       `{"type":"noul","confidence":1,"noul":0}`,
			want:        Answer{Type: "noul", Confidence: 1},
		},
		{
			name: "choice and multimedia",
			request: Request{Model: "pinned-model", Input: []InputPart{
				{Type: "text", Text: "evidence"},
				{Type: "image", MIMEType: "image/png", Data: []byte{0, 255}},
				{Type: "document", MIMEType: "application/pdf", Data: []byte("doc")},
				{Type: "audio", MIMEType: "audio/wav", Data: []byte("a")},
				{Type: "video", MIMEType: "video/mp4", Data: []byte("v")},
			}, Questions: map[string]Question{key: ChoiceQuestion("Which?", map[string]string{"a": "first", "b": "second"})}},
			wantRequest: `{"model":"pinned-model","input":[{"type":"text","text":"evidence"},{"type":"image","mime_type":"image/png","data":"AP8="},{"type":"document","mime_type":"application/pdf","data":"ZG9j"},{"type":"audio","mime_type":"audio/wav","data":"YQ=="},{"type":"video","mime_type":"video/mp4","data":"dg=="}],"questions":{"question_1-a":{"type":"choice","instructions":"Which?","criteria":{"a":"first","b":"second"}}}}`,
			reply:       `{"type":"choice","confidence":0.9,"choice":"b","probabilities":{"a":0.1,"b":0.9},"legend":{"a":"first","b":"second"}}`,
			want: Answer{Type: "choice", Confidence: 0.9, Choice: "b",
				Probabilities: map[string]float64{"a": 0.1, "b": 0.9}, Legend: map[string]string{"a": "first", "b": "second"}},
		},
		{
			name: "score",
			request: Request{Input: "evidence", Questions: map[string]Question{
				key: ScoreQuestion("How well?", []string{"poor", "good"}),
			}},
			wantRequest: `{"model":"gemini-decision-2","input":"evidence","questions":{"question_1-a":{"type":"score","instructions":"How well?","criteria":["poor","good"]}}}`,
			reply:       `{"type":"score","confidence":0.8,"score":1.75,"probabilities":{"0":0.25,"1":0.75},"legend":{"0":"poor","1":"good"}}`,
			want: Answer{Type: "score", Confidence: 0.8, Score: 1.75,
				Probabilities: map[string]float64{"0": 0.25, "1": 0.75}, Legend: map[string]string{"0": "poor", "1": "good"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("VERTEX_DECISION_PROJECT", "env-project")
			var wantWire any
			if err := json.Unmarshal([]byte(tc.wantRequest), &wantWire); err != nil {
				t.Fatal(err)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost || r.URL.Path != "/v1beta1/projects/option-project/locations/global/decisions" ||
					r.Header.Get("Authorization") != "Bearer test-token" || r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("unexpected request method, path or headers")
				}
				var wire any
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil || !reflect.DeepEqual(wire, wantWire) {
					t.Errorf("request = %v, err = %v, want %v", wire, err, wantWire)
				}
				fmt.Fprintf(w, `{"answers":{"%s":%s},"usage":{"total_tokens":25,"total_input_tokens":20,"total_output_tokens":5}}`, key, tc.reply)
			}))
			defer server.Close()
			client := NewClient(Options{BaseURL: server.URL + "/", Project: "option-project", TokenSource: testToken})
			result, err := client.Evaluate(context.Background(), tc.request)
			if err != nil || !reflect.DeepEqual(result.Answers[key], tc.want) || result.Usage != (Usage{25, 20, 5}) {
				t.Fatalf("Evaluate() = %+v, %v", result, err)
			}
			if cost := EstimateCostUSD(result.Usage); math.Abs(cost-0.000002) > 1e-15 {
				t.Errorf("cost = %g, want 0.000002", cost)
			}
		})
	}
}

func clearProjectEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"VERTEX_DECISION_PROJECT", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT"} {
		t.Setenv(name, "")
	}
}

func TestClientProjectPrecedence(t *testing.T) {
	for _, tc := range []struct {
		name                           string
		option, vertex, google, gcloud string
		want                           string
	}{
		{"option wins", "opt-project", "vertex-project", "google-project", "gcloud-project", "opt-project"},
		{"vertex env", "", "vertex-project", "google-project", "gcloud-project", "vertex-project"},
		{"google env", "", "", "google-project", "gcloud-project", "google-project"},
		{"gcloud env", "", "", "", "gcloud-project", "gcloud-project"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProjectEnv(t)
			t.Setenv("VERTEX_DECISION_PROJECT", tc.vertex)
			t.Setenv("GOOGLE_CLOUD_PROJECT", tc.google)
			t.Setenv("GCLOUD_PROJECT", tc.gcloud)
			client := NewClient(Options{Project: tc.option})
			want := DefaultBaseURL + "/v1beta1/projects/" + tc.want + "/locations/global/decisions"
			if client.configErr != nil || client.endpoint != want {
				t.Errorf("endpoint = %q, configErr = %v, want %q", client.endpoint, client.configErr, want)
			}
		})
	}
}

func TestClientProjectNotConfigured(t *testing.T) {
	clearProjectEnv(t)
	client := NewClient(Options{TokenSource: func(context.Context) (string, error) {
		t.Fatal("unconfigured project attempted authentication")
		return "", nil
	}})
	_, err := client.Evaluate(t.Context(), Request{Input: "text"})
	if err == nil || err.Error() != "vertex decisions request: project not configured" {
		t.Errorf("Evaluate() error = %v, want project not configured", err)
	}
}

func TestClientInvalidProjectDoesNotFallThrough(t *testing.T) {
	const bad = "bad/project"
	for _, tc := range []struct {
		name                           string
		option, vertex, google, gcloud string
	}{
		{"option", bad, "vertex-project", "google-project", "gcloud-project"},
		{"vertex env", "", bad, "google-project", "gcloud-project"},
		{"digit-prefixed ID in vertex env", "", "123-prod", "google-project", ""},
		{"digit-prefixed domain-scoped ID in vertex env", "", "example.com:123-prod", "google-project", ""},
		{"google env", "", "", bad, "gcloud-project"},
		{"gcloud env", "", "", "", bad},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearProjectEnv(t)
			t.Setenv("VERTEX_DECISION_PROJECT", tc.vertex)
			t.Setenv("GOOGLE_CLOUD_PROJECT", tc.google)
			t.Setenv("GCLOUD_PROJECT", tc.gcloud)
			client := NewClient(Options{Project: tc.option, TokenSource: func(context.Context) (string, error) {
				t.Fatal("invalid project attempted authentication")
				return "", nil
			}})
			_, err := client.Evaluate(t.Context(), Request{Input: "text"})
			if err == nil || err.Error() != "vertex decisions request: invalid project" {
				t.Errorf("Evaluate() error = %v, want invalid project", err)
			}
		})
	}
}

func TestClientDefaults(t *testing.T) {
	for _, tc := range []struct{ env, project string }{
		{"env-project", "env-project"},
		{"123456789", "123456789"},
		{"example.com:test-project", "example.com:test-project"},
	} {
		t.Run(tc.project, func(t *testing.T) {
			clearProjectEnv(t)
			t.Setenv("VERTEX_DECISION_PROJECT", tc.env)
			client := NewClient(Options{})
			want := DefaultBaseURL + "/v1beta1/projects/" + tc.project + "/locations/global/decisions"
			if client.endpoint != want || client.model != DefaultModel {
				t.Errorf("client endpoint/model = %q/%q, want %q/%q", client.endpoint, client.model, want, DefaultModel)
			}
		})
	}
}

func TestClientRejectsInvalidProject(t *testing.T) {
	for _, project := range []string{".", "..", "path/project", "test%2fproject", "test\\project",
		"test project", " test-project ", " ", "test-project\n", "test_project", "example..com:test-project",
		"example.com:..", "example.com:test:project", "123-prod", "example.com:123-prod"} {
		t.Run(project, func(t *testing.T) {
			check := func(options Options) {
				t.Helper()
				options.TokenSource = func(context.Context) (string, error) {
					t.Fatal("invalid project attempted authentication")
					return "", nil
				}
				_, err := NewClient(options).Evaluate(t.Context(), Request{Input: "text"})
				if err == nil || err.Error() != "vertex decisions request: invalid project" {
					t.Errorf("Evaluate() error = %v, want invalid project", err)
				}
			}
			clearProjectEnv(t)
			t.Setenv("VERTEX_DECISION_PROJECT", "env-project")
			check(Options{Project: project})
			t.Setenv("VERTEX_DECISION_PROJECT", project)
			check(Options{})
		})
	}
}

func TestEvaluateRejectsInvalidRequestsBeforeAuth(t *testing.T) {
	tooMany := make(map[string]Question)
	for i := range MaxQuestions + 1 {
		tooMany[fmt.Sprint(i)] = NoulQuestion("Same?", "", "")
	}
	for _, tc := range []struct {
		name string
		req  Request
		want string
	}{
		{"question limit", Request{Input: "text", Questions: tooMany}, "more than 1000"},
		{"empty key", Request{Input: "text", Questions: map[string]Question{"": {}}}, "invalid question key"},
		{"key length", Request{Input: "text", Questions: map[string]Question{strings.Repeat("a", 65): {}}}, "invalid question key"},
		{"key character", Request{Input: "text", Questions: map[string]Question{"bad.key": {}}}, "invalid question key"},
		{"input shape", Request{Input: 5}, "input must be"},
		{"part type", Request{Input: []InputPart{{Type: "archive"}}}, "could not encode payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewClient(Options{Project: "test-project", TokenSource: func(context.Context) (string, error) {
				t.Fatal("invalid request attempted authentication")
				return "", nil
			}})
			if _, err := client.Evaluate(context.Background(), tc.req); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Evaluate() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestEvaluateResponseErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"redirect", 307, "test-token", "http status 307"},
		{"unauthorized", 401, "test-token", "http status 401"},
		{"quota", 429, "test-token", "http status 429"},
		{"unavailable", 503, "test-token", "http status 503"},
		{"bad json", 200, "test-token", "invalid response"},
		{"oversized", 200, strings.Repeat("x", maxResponseBytes+1), "response exceeds size limit"},
		{"missing noul", 200, `{"answers":{"check":{"type":"noul","confidence":1}}}`, "invalid response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/redirected" {
					t.Error("client followed redirect")
				}
				w.Header().Set("Location", "/redirected")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer server.Close()
			client := NewClient(Options{BaseURL: server.URL, Project: "test-project", TokenSource: testToken})
			_, err := client.Evaluate(context.Background(), Request{Input: "evidence"})
			if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "test-token") {
				t.Errorf("Evaluate() error = %v, want %q with credentials omitted", err, tc.want)
			}
		})
	}

	t.Run("preserves valid usage on malformed answers", func(t *testing.T) {
		for _, tc := range []struct {
			name      string
			body      string
			wantUsage Usage
		}{
			{
				name:      "omitted answers",
				body:      `{"usage":{"total_tokens":12,"total_input_tokens":10,"total_output_tokens":2}}`,
				wantUsage: Usage{TotalTokens: 12, TotalInputTokens: 10, TotalOutputTokens: 2},
			},
			{
				name:      "missing noul",
				body:      `{"answers":{"check":{"type":"noul","confidence":1}},"usage":{"total_tokens":12,"total_input_tokens":10,"total_output_tokens":2}}`,
				wantUsage: Usage{TotalTokens: 12, TotalInputTokens: 10, TotalOutputTokens: 2},
			},
			{
				name:      "negative usage discarded",
				body:      `{"answers":{},"usage":{"total_tokens":-1,"total_input_tokens":10,"total_output_tokens":2}}`,
				wantUsage: Usage{},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, tc.body)
				}))
				defer server.Close()
				client := NewClient(Options{BaseURL: server.URL, Project: "test-project", TokenSource: testToken})
				resp, err := client.Evaluate(context.Background(), Request{Input: "evidence"})
				if err == nil || !strings.Contains(err.Error(), "invalid response") {
					t.Fatalf("Evaluate() error = %v, want invalid response", err)
				}
				if resp.Usage != tc.wantUsage {
					t.Errorf("Evaluate() usage = %+v, want %+v", resp.Usage, tc.wantUsage)
				}
			})
		}
	})
}

func TestEvaluateTokenErrorIsRedacted(t *testing.T) {
	client := NewClient(Options{Project: "test-project", TokenSource: func(context.Context) (string, error) {
		return "", errors.New("echoed secret")
	}})
	_, err := client.Evaluate(context.Background(), Request{Input: "text"})
	if err == nil || err.Error() != "vertex decisions request: could not obtain access token" {
		t.Fatalf("Evaluate() error = %v", err)
	}
}

func TestEvaluateCancellation(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer server.Close()
	defer close(release)
	client := NewClient(Options{BaseURL: server.URL, Project: "test-project", TokenSource: testToken})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := client.Evaluate(ctx, Request{Input: "evidence"})
		result <- err
	}()
	select {
	case <-started:
		cancel()
	case <-ctx.Done():
		t.Fatal("request did not reach test server")
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Errorf("Evaluate() error = %v, want context canceled", err)
	}
}

func TestMetadataTokenCachingAndFallback(t *testing.T) {
	for _, tc := range []struct {
		name, body        string
		status            int
		elapsed           []time.Duration
		want              []string
		wantMetadataCalls int
		wantFallbackCalls int
	}{
		{"refresh at sixty seconds", `{"access_token":"metadata-%d","expires_in":120}`, 200,
			[]time.Duration{0, 59 * time.Second, time.Minute},
			[]string{"metadata-1", "metadata-1", "metadata-2"}, 2, 0},
		{"gcloud token cached for five minutes", "", 503,
			[]time.Duration{0, 5*time.Minute - time.Second, 5 * time.Minute},
			[]string{"gcloud-1", "gcloud-1", "gcloud-2"}, 2, 2},
		{"malformed metadata", `{"expires_in":120}`, 200,
			[]time.Duration{0, time.Minute}, []string{"gcloud-1", "gcloud-1"}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			httpClient := &http.Client{Transport: testTransport(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if r.Method != http.MethodGet || r.Header.Get("Metadata-Flavor") != "Google" {
					t.Error("missing metadata request method or flavor")
				}
				w.Header().Set("Metadata-Flavor", "Google")
				w.WriteHeader(tc.status)
				if strings.Contains(tc.body, "%d") {
					fmt.Fprintf(w, tc.body, requests)
				} else {
					fmt.Fprint(w, tc.body)
				}
			})}
			start := time.Now()
			now := start
			fallbackCalls := 0
			source := cachedTokens{
				gate: make(chan struct{}, 1), url: metadataURL, http: httpClient,
				now: func() time.Time { return now },
				fallback: func(context.Context) (string, error) {
					fallbackCalls++
					return fmt.Sprintf("gcloud-%d", fallbackCalls), nil
				},
			}
			for i, elapsed := range tc.elapsed {
				now = start.Add(elapsed)
				if token, err := source.token(context.Background()); err != nil || token != tc.want[i] {
					t.Errorf("token call %d = %q, %v, want %q", i, token, err, tc.want[i])
				}
			}
			if requests != tc.wantMetadataCalls || fallbackCalls != tc.wantFallbackCalls {
				t.Errorf("metadata/fallback calls = %d/%d, want %d/%d", requests, fallbackCalls, tc.wantMetadataCalls, tc.wantFallbackCalls)
			}
		})
	}
}

func TestMetadataUnavailabilityCachedWithoutToken(t *testing.T) {
	requests := 0
	httpClient := &http.Client{Transport: testTransport(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusServiceUnavailable)
	})}
	start := time.Now()
	now := start
	fallbackErr := errors.New("gcloud unavailable")
	source := cachedTokens{
		gate: make(chan struct{}, 1), url: metadataURL, http: httpClient,
		now:      func() time.Time { return now },
		fallback: func(context.Context) (string, error) { return "", fallbackErr },
	}
	for _, tc := range []struct {
		elapsed  time.Duration
		requests int
	}{
		{0, 1},
		{5*time.Minute - time.Second, 1},
		{5 * time.Minute, 2},
	} {
		now = start.Add(tc.elapsed)
		if token, err := source.token(t.Context()); token != "" || !errors.Is(err, fallbackErr) {
			t.Errorf("token() = %q, %v, want fallback error", token, err)
		}
		if requests != tc.requests {
			t.Errorf("metadata requests after %v = %d, want %d", tc.elapsed, requests, tc.requests)
		}
	}
}

func TestEvaluateUnauthorizedInvalidatesCachedToken(t *testing.T) {
	var metadataCalls, decisionCalls int
	httpClient := &http.Client{Transport: testTransport(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.String() == metadataURL {
			metadataCalls++
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		decisionCalls++
		switch decisionCalls {
		case 1:
			if got := r.Header.Get("Authorization"); got != "Bearer gcloud-1" {
				t.Errorf("first Authorization = %q", got)
			}
			w.WriteHeader(http.StatusUnauthorized)
		case 2, 3:
			if got := r.Header.Get("Authorization"); got != "Bearer gcloud-2" {
				t.Errorf("Authorization on request %d = %q", decisionCalls, got)
			}
			fmt.Fprint(w, `{"answers":{}}`)
		default:
			t.Errorf("unexpected request %d", decisionCalls)
		}
	})}
	original := defaultTokens
	t.Cleanup(func() { defaultTokens = original })
	fallbackCalls := 0
	defaultTokens = &cachedTokens{
		gate: make(chan struct{}, 1), url: metadataURL, http: httpClient,
		now: time.Now,
		fallback: func(context.Context) (string, error) {
			fallbackCalls++
			return fmt.Sprintf("gcloud-%d", fallbackCalls), nil
		},
	}
	client := NewClient(Options{Project: "test-project", HTTPClient: httpClient})
	req := Request{Input: "text"}
	if _, err := client.Evaluate(t.Context(), req); err == nil || !strings.Contains(err.Error(), "http status 401") {
		t.Fatalf("Evaluate() error = %v, want HTTP 401", err)
	}
	if decisionCalls != 1 {
		t.Fatalf("decision requests after HTTP 401 = %d, want 1", decisionCalls)
	}
	if _, err := client.Evaluate(t.Context(), req); err != nil {
		t.Fatalf("Evaluate() with refreshed token: %v", err)
	}
	client.invalidateToken("gcloud-1") // Simulate a late 401 for the previous token.
	if _, err := client.Evaluate(t.Context(), req); err != nil {
		t.Fatalf("Evaluate() after stale 401: %v", err)
	}
	if metadataCalls != 1 || fallbackCalls != 2 {
		t.Errorf("metadata/fallback calls = %d/%d, want 1/2", metadataCalls, fallbackCalls)
	}
}

func TestGcloudToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("CLOUDSDK_CORE_DISABLE_PROMPTS", "0")
	script := `#!/bin/sh
[ "$CLOUDSDK_CORE_DISABLE_PROMPTS" = 1 ] &&
[ "$*" = "auth print-access-token --quiet" ] || exit 2
printf 'gcloud-test-token\n'
`
	if err := os.WriteFile(filepath.Join(dir, "gcloud"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if got, err := gcloudToken(context.Background()); err != nil || got != "gcloud-test-token" {
		t.Errorf("gcloudToken() = %q, %v", got, err)
	}
}

func testToken(context.Context) (string, error) { return "test-token", nil }

type testTransport http.HandlerFunc

func (f testTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Body != nil {
		defer req.Body.Close()
	}
	rec := httptest.NewRecorder()
	f(rec, req)
	return rec.Result(), nil
}
