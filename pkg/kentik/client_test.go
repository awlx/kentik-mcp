package kentik

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// fakeAPI answers requests with statuses, the last of which repeats.
type fakeAPI struct {
	statuses   []int
	retryAfter string
	times      []time.Time
	bodies     []string
}

func (f *fakeAPI) client() *Client {
	return NewClient(Config{HTTPClient: &http.Client{Transport: f}})
}

func (f *fakeAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		f.bodies = append(f.bodies, string(b))
	}
	f.times = append(f.times, time.Now())
	status := f.statuses[0]
	if len(f.statuses) > 1 {
		f.statuses = f.statuses[1:]
	}
	h := http.Header{}
	if f.retryAfter != "" {
		h.Set("Retry-After", f.retryAfter)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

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
			synctest.Test(t, func(t *testing.T) {
				f := &fakeAPI{statuses: tt.statuses, retryAfter: tt.retryAfter}
				_, err := f.client().Query(t.Context(), "/topXdata", map[string]int{"a": 1})
				if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
					t.Errorf("error %v, want %q", err, tt.wantErr)
				}
				var waits []time.Duration
				for i := 1; i < len(f.times); i++ {
					waits = append(waits, f.times[i].Sub(f.times[i-1]))
				}
				if !slices.Equal(waits, tt.want) {
					t.Errorf("waits %v, want %v", waits, tt.want)
				}
				for _, body := range f.bodies {
					if body != `{"a":1}` {
						t.Errorf("wrong body %q", body)
					}
				}
			})
		})
	}
}

// TestRetryBudget checks that requests of the same context wait for a limited
// time in total, and are not sent after that.
func TestRetryBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeAPI{statuses: []int{429}}
		c := f.client()
		ctx := WithRetryBudget(t.Context())
		start := time.Now()
		for range 6 {
			if _, err := c.Query(ctx, "/topXdata", nil); err == nil || !strings.Contains(err.Error(), "rate limit") {
				t.Errorf("error %v", err)
			}
		}
		if d := time.Since(start); d != 30*time.Second || len(f.times) != 5 {
			t.Errorf("%d requests in %v", len(f.times), d)
		}
		// Another tool call has its own budget.
		f.statuses = []int{200}
		if _, err := c.Query(WithRetryBudget(t.Context()), "/topXdata", nil); err != nil {
			t.Error(err)
		}
	})

	synctest.Test(t, func(t *testing.T) {
		f := &fakeAPI{statuses: []int{429, 200, 429, 429, 429}, retryAfter: "12"}
		c := f.client()
		ctx := WithRetryBudget(t.Context())
		start := time.Now()
		if _, err := c.Query(ctx, "/topXdata", nil); err != nil {
			t.Error(err)
		}
		if _, err := c.Query(ctx, "/topXdata", nil); err == nil {
			t.Error("waited for too long")
		}
		if d := time.Since(start); d != 24*time.Second {
			t.Errorf("waited %v", d)
		}
	})
}

func TestRetryCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := &fakeAPI{statuses: []int{429}}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		start := time.Now()
		_, err := f.client().Query(ctx, "/topXdata", nil)
		if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != 3*time.Second || len(f.times) != 2 {
			t.Errorf("%d requests in %v: %v", len(f.times), time.Since(start), err)
		}
	})
}

func TestParseRetryAfterDate(t *testing.T) {
	if got := parseRetryAfter(time.Now().Add(20 * time.Second).UTC().Format(http.TimeFormat)); got < 18*time.Second || got > 21*time.Second {
		t.Errorf("got %v", got)
	}
	if got := parseRetryAfter(time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)); got != 0 {
		t.Errorf("past date: %v", got)
	}
}

// TestAPIError checks that error responses are shown in short.
func TestAPIError(t *testing.T) {
	long := strings.Repeat("x", 600)
	for _, tt := range []struct{ body, want string }{
		{"", "API error 502"},
		{" \n", "API error 502"},
		{`{"error":"bad"}`, `API error 502: {"error":"bad"}`},
		{long, "API error 502: " + long[:500] + "..."},
		{strings.Repeat("ä", 600), "API error 502: " + strings.Repeat("ä", 500) + "..."},
	} {
		if got := apiError(502, []byte(tt.body)).Error(); got != tt.want {
			t.Errorf("body %.20q: got %.40q, want %.40q", tt.body, got, tt.want)
		}
	}
}
