package kentik

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRetry(t *testing.T) {
	const s = time.Second
	tests := []struct {
		name       string
		statuses   []int // of the responses, the last of which repeats
		retryAfter string
		want       []time.Duration // waits
		wantErr    string
	}{
		{"success", []int{200}, "", nil, ""},
		{"one retry", []int{429, 200}, "", []time.Duration{2 * s}, ""},
		{"backoff", []int{429, 429, 429, 429, 200}, "", []time.Duration{2 * s, 4 * s, 8 * s, 16 * s}, ""},
		{"gives up", []int{429}, "", []time.Duration{2 * s, 4 * s, 8 * s, 16 * s}, "retry later"},
		{"retry after", []int{429, 429, 200}, "10", []time.Duration{10 * s, 10 * s}, ""},
		{"retry after less", []int{429, 200}, "1", []time.Duration{2 * s}, ""},
		{"retry after too long", []int{429}, "1800", nil, "retry in 30m0s"},
		{"invalid retry after", []int{429, 200}, "soon", []time.Duration{2 * s}, ""},
		{"negative retry after", []int{429, 200}, "-5", []time.Duration{2 * s}, ""},
		{"other error", []int{500}, "10", nil, "API error 500"},
		{"other error after retry", []int{429, 400}, "", []time.Duration{2 * s}, "API error 400"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var waits []time.Duration
			requests := 0
			c := NewClient(Config{
				Sleep: func(d time.Duration) { waits = append(waits, d) },
				HTTPClient: &http.Client{Transport: roundTripper(func(r *http.Request) (*http.Response, error) {
					body, _ := io.ReadAll(r.Body)
					if string(body) != `{"a":1}` {
						t.Errorf("request %d has body %q", requests, body)
					}
					status := tt.statuses[min(requests, len(tt.statuses)-1)]
					requests++
					h := http.Header{}
					if tt.retryAfter != "" {
						h.Set("Retry-After", tt.retryAfter)
					}
					return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
				})},
			})
			_, err := c.Query("/topXdata", map[string]int{"a": 1})
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("error %v, want %q", err, tt.wantErr)
			}
			if !slices.Equal(waits, tt.want) || requests != len(tt.want)+1 {
				t.Errorf("%d requests, waits %v, want %v", requests, waits, tt.want)
			}
		})
	}
}

func TestParseRetryAfterDate(t *testing.T) {
	if got := parseRetryAfter(time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat)); got < 18*time.Second || got > 21*time.Second {
		t.Errorf("got %v", got)
	}
	if got := parseRetryAfter(time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)); got != 0 {
		t.Errorf("past date: %v", got)
	}
}
