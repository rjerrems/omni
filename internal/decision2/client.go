// Package decision2 calls the Vertex AI Decisions API.
package decision2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
)

const (
	DefaultBaseURL = "https://aiplatform.googleapis.com"
	DefaultModel   = "gemini-decision-2"
	MaxQuestions   = 1000

	maxResponseBytes = 4 << 20
)

var questionKey = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

var (
	projectID     = regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`)
	projectNumber = regexp.MustCompile(`^[0-9]+$`)
	projectDomain = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)
)

// ValidProject reports whether project is a project ID, project number, or legacy domain-scoped ID.
func ValidProject(project string) bool {
	domain, id, scoped := strings.Cut(project, ":")
	if scoped {
		return projectDomain.MatchString(domain) && projectID.MatchString(id)
	}
	return projectID.MatchString(project) || projectNumber.MatchString(project)
}

// TokenSource returns an OAuth2 access token.
type TokenSource func(ctx context.Context) (string, error)

// Options configures a Decisions client. Zero values select the defaults.
type Options struct {
	BaseURL     string
	Project     string
	Model       string
	HTTPClient  *http.Client
	TokenSource TokenSource
}

// Client is safe for concurrent use with a concurrent-safe token source.
type Client struct {
	endpoint        string
	model           string
	http            *http.Client
	token           TokenSource
	invalidateToken func(string)
	configErr       error
}

// NewClient constructs a client without obtaining credentials or making a request.
// Evaluate reports any invalid project configuration before attempting authentication.
func NewClient(options Options) *Client {
	if options.BaseURL == "" {
		options.BaseURL = DefaultBaseURL
	}
	if options.Project == "" {
		for _, name := range []string{"VERTEX_DECISION_PROJECT", "GOOGLE_CLOUD_PROJECT", "GCLOUD_PROJECT"} {
			if options.Project = os.Getenv(name); options.Project != "" {
				break
			}
		}
	}
	if options.Project == "" {
		return &Client{configErr: fmt.Errorf("vertex decisions request: project not configured")}
	}
	if !ValidProject(options.Project) {
		return &Client{configErr: fmt.Errorf("vertex decisions request: invalid project")}
	}
	if options.Model == "" {
		options.Model = DefaultModel
	}
	if options.HTTPClient == nil {
		options.HTTPClient = http.DefaultClient
	}
	client := *options.HTTPClient
	client.CheckRedirect = rejectRedirect
	c := &Client{
		endpoint: strings.TrimRight(options.BaseURL, "/") + "/v1beta1/projects/" + url.PathEscape(options.Project) + "/locations/global/decisions",
		model:    options.Model,
		http:     &client,
		token:    options.TokenSource,
	}
	if c.token == nil {
		c.token = defaultTokens.token
		c.invalidateToken = defaultTokens.invalidate
	}
	return c
}

func rejectRedirect(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// Request carries either a string or a []InputPart as Input.
type Request struct {
	Model     string              `json:"model"`
	Input     any                 `json:"input"`
	Questions map[string]Question `json:"questions"`
}

// InputPart contains text or raw media bytes. Media bytes are base64 encoded on the wire.
type InputPart struct {
	Type     string
	Text     string
	MIMEType string
	Data     []byte
}

func (p InputPart) MarshalJSON() ([]byte, error) {
	switch p.Type {
	case "text":
		return json.Marshal(struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{p.Type, p.Text})
	case "image", "document", "audio", "video":
		return json.Marshal(struct {
			Type     string `json:"type"`
			MIMEType string `json:"mime_type"`
			Data     string `json:"data"`
		}{p.Type, p.MIMEType, base64.StdEncoding.EncodeToString(p.Data)})
	default:
		return nil, fmt.Errorf("invalid decision input part type")
	}
}

// Question specifies the decision type and any type-specific criteria.
type Question struct {
	Type         string `json:"type"`
	Instructions string `json:"instructions"`
	Criteria     any    `json:"criteria,omitempty"`
}

func NoulQuestion(instructions, trueDesc, falseDesc string) Question {
	q := Question{Type: "noul", Instructions: instructions}
	if trueDesc != "" || falseDesc != "" {
		q.Criteria = struct {
			TrueDescription  string `json:"true_description"`
			FalseDescription string `json:"false_description"`
		}{trueDesc, falseDesc}
	}
	return q
}

func ChoiceQuestion(instructions string, criteria map[string]string) Question {
	return Question{Type: "choice", Instructions: instructions, Criteria: criteria}
}

func ScoreQuestion(instructions string, criteria []string) Question {
	return Question{Type: "score", Instructions: instructions, Criteria: criteria}
}

type Answer struct {
	Type          string             `json:"type"`
	Confidence    float64            `json:"confidence"`
	Noul          float64            `json:"noul"`
	Choice        string             `json:"choice"`
	Score         float64            `json:"score"`
	Probabilities map[string]float64 `json:"probabilities"`
	Legend        map[string]string  `json:"legend"`
}

func (a *Answer) UnmarshalJSON(data []byte) error {
	type wireAnswer Answer
	var wire struct {
		wireAnswer
		Noul *float64 `json:"noul"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	if wire.wireAnswer.Type == "noul" && wire.Noul == nil {
		return fmt.Errorf("missing noul value")
	}
	*a = Answer(wire.wireAnswer)
	if wire.Noul != nil {
		a.Noul = *wire.Noul
	}
	return nil
}

type Usage struct {
	TotalTokens       int `json:"total_tokens"`
	TotalInputTokens  int `json:"total_input_tokens"`
	TotalOutputTokens int `json:"total_output_tokens"`
}

type Response struct {
	Answers map[string]Answer `json:"answers"`
	Usage   Usage             `json:"usage"`
}

// EstimateCostUSD estimates cost at $0.10 per million input tokens.
func EstimateCostUSD(usage Usage) float64 {
	return float64(usage.TotalInputTokens) * (0.10 / 1_000_000)
}

// Evaluate submits a batch of questions with shared input.
func (c *Client) Evaluate(ctx context.Context, request Request) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, fmt.Errorf("vertex decisions request: %w", err)
	}
	if c.configErr != nil {
		return Response{}, c.configErr
	}
	if len(request.Questions) > MaxQuestions {
		return Response{}, fmt.Errorf("vertex decisions request: more than %d questions", MaxQuestions)
	}
	for key := range request.Questions {
		if !questionKey.MatchString(key) {
			return Response{}, fmt.Errorf("vertex decisions request: invalid question key")
		}
	}
	switch input := request.Input.(type) {
	case string:
	case []InputPart:
		if input == nil {
			request.Input = []InputPart{}
		}
	default:
		return Response{}, fmt.Errorf("vertex decisions request: input must be text or input parts")
	}
	if request.Questions == nil {
		request.Questions = map[string]Question{}
	}
	if request.Model == "" {
		request.Model = c.model
	}
	body, err := json.Marshal(request)
	if err != nil {
		return Response{}, fmt.Errorf("vertex decisions request: could not encode payload")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return Response{}, fmt.Errorf("vertex decisions request: invalid endpoint")
	}
	token, err := c.token(ctx)
	if err != nil || !validToken(token) {
		return Response{}, requestError(ctx, "could not obtain access token")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return Response{}, requestError(ctx, "transport failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized && c.invalidateToken != nil {
		c.invalidateToken(token)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Response{}, fmt.Errorf("vertex decisions request: http status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return Response{}, requestError(ctx, "could not read response")
	}
	if len(data) > maxResponseBytes {
		return Response{}, fmt.Errorf("vertex decisions request: response exceeds size limit")
	}
	var result Response
	err = json.Unmarshal(data, &result)
	var usageOnly struct {
		Usage Usage `json:"usage"`
	}
	usageErr := json.Unmarshal(data, &usageOnly)
	validUsage := usageErr == nil &&
		usageOnly.Usage.TotalTokens >= 0 &&
		usageOnly.Usage.TotalInputTokens >= 0 &&
		usageOnly.Usage.TotalOutputTokens >= 0
	if err != nil || result.Answers == nil || !validUsage {
		if validUsage {
			return Response{Usage: usageOnly.Usage}, fmt.Errorf("vertex decisions request: invalid response")
		}
		return Response{}, fmt.Errorf("vertex decisions request: invalid response")
	}
	return result, nil
}

// External error text can contain credentials, including tokens echoed by the server.
func requestError(ctx context.Context, message string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("vertex decisions request: %w", err)
	}
	return fmt.Errorf("vertex decisions request: %s", message)
}
