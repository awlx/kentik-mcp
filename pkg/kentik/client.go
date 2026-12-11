package kentik

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Config holds the credentials and region for authenticating with Kentik.
type Config struct {
	Email    string
	APIToken string
	Region   string // "US" (default) or "EU"

	// HTTPClient overrides the default HTTP client if set.
	HTTPClient *http.Client
}

// Client is an HTTP client for the Kentik API.
type Client struct {
	email     string
	apiToken  string
	v6Base    string
	queryBase string
	http      *http.Client
}

// NewClient creates a new Kentik API client.
func NewClient(cfg Config) *Client {
	region := strings.ToUpper(cfg.Region)
	tld := "com"
	if region == "EU" {
		tld = "eu"
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 120 * time.Second}
	}
	return &Client{
		email:     cfg.Email,
		apiToken:  cfg.APIToken,
		v6Base:    "https://grpc.api.kentik." + tld,
		queryBase: "https://api.kentik." + tld + "/api/v5/query",
		http:      httpClient,
	}
}

func (c *Client) headers() map[string]string {
	return map[string]string{
		"X-CH-Auth-Email":     c.email,
		"X-CH-Auth-API-Token": c.apiToken,
		"Content-Type":        "application/json",
	}
}

// Kentik limits requests per minute and per hour. Waiting helps with the
// former only, and MCP clients do not wait for long.
const (
	firstRetryDelay = 2 * time.Second // doubles with each retry
	maxRetryWait    = 30 * time.Second
)

// retryBudget limits how long requests wait for rate limits in total.
type retryBudget struct {
	mu   sync.Mutex
	left time.Duration
	err  error // set once there is no time left to wait
}

type retryBudgetKey struct{}

// WithRetryBudget returns a context whose requests share a limit on how long
// they wait for rate limits. Once they reach it, all further ones fail. By
// default, each request has its own limit.
func WithRetryBudget(ctx context.Context) context.Context {
	return context.WithValue(ctx, retryBudgetKey{}, &retryBudget{left: maxRetryWait})
}

// spend takes wait from the budget. If there is not enough left, it fails
// with err, as do further requests.
func (b *retryBudget) spend(wait time.Duration, err error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if wait > b.left {
		b.err = err
		return err
	}
	b.left -= wait
	return nil
}

func (b *retryBudget) exhausted() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// doRequest sends a request. It retries if Kentik rejects it because of a
// rate limit.
func (c *Client) doRequest(ctx context.Context, method, url string, body interface{}) (json.RawMessage, error) {
	var reqBody []byte
	if body != nil {
		var err error
		if reqBody, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
	}

	budget, ok := ctx.Value(retryBudgetKey{}).(*retryBudget)
	if !ok {
		budget = &retryBudget{left: maxRetryWait}
	}
	// Requests of every method are retried, including POSTs that start
	// something such as an AI Advisor chat. This assumes that Kentik rejects a
	// request with 429 before acting on it, as rate limiters do.
	for delay := firstRetryDelay; ; delay *= 2 {
		if err := budget.exhausted(); err != nil {
			return nil, err
		}
		data, status, retryAfter, err := c.send(ctx, method, url, reqBody)
		if status != http.StatusTooManyRequests {
			return data, err
		}
		when := "later"
		if retryAfter > 0 {
			when = "in " + retryAfter.String()
		}
		wait := max(delay, retryAfter)
		if err := budget.spend(wait, fmt.Errorf("rate limit of Kentik exceeded, retry %s: %w", when, err)); err != nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

// send sends a request once. The status is 0 if there was no response.
func (c *Client) send(ctx context.Context, method, url string, body []byte) (data json.RawMessage, status int, retryAfter time.Duration, err error) {
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reqBody)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("create request: %w", err)
	}
	for k, v := range c.headers() {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, 0, fmt.Errorf("execute request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, 0, fmt.Errorf("read response body: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), apiError(resp.StatusCode, respBody)
	}

	return json.RawMessage(respBody), resp.StatusCode, 0, nil
}

// maxErrorBody is how much of an error response is shown, as it may be a
// large HTML page of a proxy.
const maxErrorBody = 500

// apiError describes an error response.
func apiError(status int, body []byte) error {
	text := strings.TrimSpace(strings.ToValidUTF8(string(body), ""))
	if text == "" {
		return fmt.Errorf("API error %d", status)
	}
	if r := []rune(text); len(r) > maxErrorBody {
		text = string(r[:maxErrorBody]) + "..."
	}
	return fmt.Errorf("API error %d: %s", status, text)
}

// parseRetryAfter parses a Retry-After header, which holds seconds or a date.
// It returns 0 if the header is missing or invalid.
func parseRetryAfter(s string) time.Duration {
	if seconds, err := strconv.Atoi(s); err == nil {
		return time.Duration(min(max(seconds, 0), 86400)) * time.Second
	}
	if t, err := http.ParseTime(s); err == nil {
		return max(time.Until(t).Round(time.Second), 0)
	}
	return 0
}

// V6 makes a request to the Kentik V6 gRPC-gateway API.
// path should be the full path e.g. "/synthetics/v202309/tests".
func (c *Client) V6(ctx context.Context, method, path string, body interface{}) (json.RawMessage, error) {
	url := c.v6Base + path
	return c.doRequest(ctx, method, url, body)
}

// Query posts to the Kentik Query API, e.g. "/topXdata".
//
// Kentik has no V6 API for flow queries, so this is the only remaining use of
// V5. Use V6 for everything else.
func (c *Client) Query(ctx context.Context, path string, body interface{}) (json.RawMessage, error) {
	return c.doRequest(ctx, "POST", c.queryBase+path, body)
}
