package decision2

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"
)

const (
	metadataURL        = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
	authTimeout        = 1500 * time.Millisecond
	refreshLead        = 60 * time.Second
	fallbackTTL        = 5 * time.Minute
	metadataRetryDelay = 5 * time.Minute
)

var defaultTokens = &cachedTokens{
	gate: make(chan struct{}, 1),
	url:  metadataURL,
	http: &http.Client{
		// Use a direct connection so metadata credentials never traverse an HTTP proxy.
		Transport:     &http.Transport{},
		CheckRedirect: rejectRedirect,
	},
	now:      time.Now,
	fallback: gcloudToken,
}

type cachedTokens struct {
	gate     chan struct{}
	url      string
	http     *http.Client
	now      func() time.Time
	fallback TokenSource

	cached          atomic.Pointer[cachedToken]
	metadataRetryAt time.Time
}

type cachedToken struct {
	value     string
	refreshAt time.Time
}

func (c *cachedTokens) token(ctx context.Context) (string, error) {
	// Serialize refreshes while allowing callers to cancel while waiting.
	select {
	case c.gate <- struct{}{}:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	defer func() { <-c.gate }()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	now := c.now()
	if token := c.cached.Load(); token != nil && now.Before(token.refreshAt) {
		return token.value, nil
	}
	if !now.Before(c.metadataRetryAt) {
		if token, lifetime := c.metadataToken(ctx); token != "" {
			c.cached.Store(&cachedToken{value: token, refreshAt: now.Add(lifetime - refreshLead)})
			return token, nil
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
		c.metadataRetryAt = c.now().Add(metadataRetryDelay)
	}
	token, err := c.fallback(ctx)
	if err == nil && validToken(token) {
		c.cached.Store(&cachedToken{value: token, refreshAt: c.now().Add(fallbackTTL)})
	}
	return token, err
}

func (c *cachedTokens) invalidate(rejected string) {
	// A late 401 must not evict a different token refreshed by another request.
	if token := c.cached.Load(); token != nil && token.value == rejected {
		c.cached.CompareAndSwap(token, nil)
	}
}

func (c *cachedTokens) metadataToken(ctx context.Context) (string, time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	if err != nil {
		return "", 0
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Metadata-Flavor") != "Google" {
		return "", 0
	}
	const maxTokenBytes = 64 << 10
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxTokenBytes+1))
	if err != nil || len(data) > maxTokenBytes {
		return "", 0
	}
	var token struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}
	if json.Unmarshal(data, &token) != nil || !validToken(token.AccessToken) ||
		token.ExpiresIn <= 0 || token.ExpiresIn > (1<<63-1)/int64(time.Second) {
		return "", 0
	}
	return token.AccessToken, time.Duration(token.ExpiresIn) * time.Second
}

func gcloudToken(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, authTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "gcloud", "auth", "print-access-token", "--quiet")
	cmd.Env = append(cmd.Environ(), "CLOUDSDK_CORE_DISABLE_PROMPTS=1")
	cmd.WaitDelay = 100 * time.Millisecond
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	token := strings.TrimSpace(string(out))
	if err != nil || !validToken(token) {
		return "", fmt.Errorf("gcloud access token unavailable")
	}
	// gcloud does not return an expiry with this command.
	return token, nil
}

func validToken(token string) bool {
	return token != "" && strings.IndexFunc(token, func(r rune) bool { return r <= ' ' || r >= 127 }) < 0
}
