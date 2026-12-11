package tools_test

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

// transport answers requests with a status and body.
type transport func(r *http.Request) (int, string)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	status, body := f(r)
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func (f transport) call(t *testing.T, ctx context.Context, tool string, args map[string]any) (*mcp.CallToolResult, error) {
	t.Helper()
	c := connectWith(t, kentik.Config{HTTPClient: &http.Client{Transport: f}})
	var req mcp.CallToolRequest
	req.Params.Name = tool
	req.Params.Arguments = args
	return c.CallTool(ctx, req)
}

// TestRateLimitedCall checks that a call with many queries waits for the rate
// limit only once.
func TestRateLimitedCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		queries := 0
		f := transport(func(r *http.Request) (int, string) {
			if r.Method == "GET" {
				return 200, devicesJSON
			}
			queries++
			return 429, "slow down"
		})
		start := time.Now()
		res, err := f.call(t, t.Context(), "kentik_compare_sites", map[string]any{"sites": "AMS,FRA,AMS,FRA,AMS,FRA", "dimension": "AS_dst"})
		if err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > 30*time.Second || queries != 5 {
			t.Errorf("%d queries in %v", queries, d)
		}
		checkContains(t, text(t, res), "rate limit of Kentik exceeded")
	})
}

func TestCancelRateLimitedCall(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requests := 0
		f := transport(func(r *http.Request) (int, string) {
			requests++
			return 429, "slow down"
		})
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		_, _ = f.call(t, ctx, "kentik_list_sites", nil)
		time.Sleep(time.Minute)
		if requests != 2 { // at 0 and 2 s
			t.Errorf("%d requests", requests)
		}
	})
}

func TestAIAdvisor(t *testing.T) {
	const start = `{"id":"s1"}`
	for _, tt := range []struct {
		name string
		poll func(n int) (int, string) // the nth poll
		want string
		took time.Duration
	}{
		{"answer", func(n int) (int, string) {
			if n < 3 {
				return 200, `{"id":"s1","status":"SESSION_STATUS_PROCESSING"}`
			}
			return 200, `{"id":"s1","status":"SESSION_STATUS_COMPLETED","messages":[{"finalAnswer":"42"}]}`
		}, "42", 6 * time.Second},
		{"timeout", func(int) (int, string) { return 200, `{"id":"s1"}` }, "timed out after 1m30s. Session ID: s1", 90 * time.Second},
		{"rate limited", func(int) (int, string) { return 429, "" }, "rate limit of Kentik exceeded, retry later: API error 429: . Session ID: s1", 32 * time.Second},
		{"sometimes rate limited", func(n int) (int, string) {
			if n%4 == 0 && n < 50 {
				return 429, ""
			}
			return 200, `{"id":"s1"}`
		}, "timed out after 1m30s. Session ID: s1", 90 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				polls := 0
				f := transport(func(r *http.Request) (int, string) {
					if r.Method != "GET" {
						return 200, start
					}
					polls++
					return tt.poll(polls)
				})
				begin := time.Now()
				res, err := f.call(t, t.Context(), "kentik_ai_advisor", map[string]any{"question": "?"})
				if err != nil {
					t.Fatal(err)
				}
				checkContains(t, text(t, res), tt.want)
				if d := time.Since(begin); d != tt.took {
					t.Errorf("took %v, want %v", d, tt.took)
				}
			})
		})
	}
}
