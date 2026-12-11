package kentik

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Config holds the credentials and region for authenticating with Kentik.
type Config struct {
	Email    string
	APIToken string
	Region   string // "US" (default) or "EU"

	// HTTPClient overrides the default HTTP client if set.
	HTTPClient *http.Client

	// Sleep overrides time.Sleep if set.
	Sleep func(time.Duration)
}

// Client is an HTTP client for the Kentik API.
type Client struct {
	email     string
	apiToken  string
	v6Base    string
	queryBase string
	http      *http.Client
	sleep     func(time.Duration)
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
	sleep := cfg.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}
	return &Client{
		email:     cfg.Email,
		apiToken:  cfg.APIToken,
		v6Base:    "https://grpc.api.kentik." + tld,
		queryBase: "https://api.kentik." + tld + "/api/v5/query",
		http:      httpClient,
		sleep:     sleep,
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
	maxRetryDelay   = 30 * time.Second
	maxRetries      = 4
)

// doRequest sends a request. It retries if Kentik rejects it because of a
// rate limit.
func (c *Client) doRequest(method, url string, body interface{}) (json.RawMessage, error) {
	var reqBody []byte
	if body != nil {
		var err error
		if reqBody, err = json.Marshal(body); err != nil {
			return nil, fmt.Errorf("marshal request body: %w", err)
		}
	}

	delay := firstRetryDelay
	for retries := 0; ; retries++ {
		data, status, retryAfter, err := c.send(method, url, reqBody)
		if status != http.StatusTooManyRequests {
			return data, err
		}
		wait := max(delay, retryAfter)
		if retries == maxRetries || wait > maxRetryDelay {
			if retryAfter > 0 {
				return nil, fmt.Errorf("rate limit of Kentik exceeded, retry in %s: %w", retryAfter, err)
			}
			return nil, fmt.Errorf("rate limit of Kentik exceeded, retry later: %w", err)
		}
		c.sleep(wait)
		delay *= 2
	}
}

// send sends a request once. The status is 0 if there was no response.
func (c *Client) send(method, url string, body []byte) (data json.RawMessage, status int, retryAfter time.Duration, err error) {
	var reqBody io.Reader
	if body != nil {
		reqBody = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, reqBody)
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
		return nil, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After")), fmt.Errorf("API error %d: %s", resp.StatusCode, string(respBody))
	}

	return json.RawMessage(respBody), resp.StatusCode, 0, nil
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
func (c *Client) V6(method, path string, body interface{}) (json.RawMessage, error) {
	url := c.v6Base + path
	return c.doRequest(method, url, body)
}

// Query posts to the Kentik Query API, e.g. "/topXdata".
//
// Kentik has no V6 API for flow queries, so this is the only remaining use of
// V5. Use V6 for everything else.
func (c *Client) Query(path string, body interface{}) (json.RawMessage, error) {
	return c.doRequest("POST", c.queryBase+path, body)
}
