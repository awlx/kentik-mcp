package tools_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	bgpURL          = grpcHost + "/bgp_monitoring/v202210"
	capacityPlanURL = "GET " + grpcHost + "/capacity_plan/v202212/capacity_plan"
)

// flowServer is a fakeKentik that answers flow queries by their content.
type flowServer struct {
	fakeKentik
	rows    func(query map[string]any) []map[string]any
	queries []map[string]any
}

func (f *flowServer) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method+" "+r.URL.String() != topXURL {
		return f.fakeKentik.RoundTrip(r)
	}
	var body struct {
		Queries []struct {
			Query map[string]any `json:"query"`
		} `json:"queries"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		return nil, err
	}
	query := body.Queries[0].Query
	f.queries = append(f.queries, query)
	resp, err := json.Marshal(map[string]any{"results": []any{map[string]any{"data": f.rows(query)}}})
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(resp))), Request: r}, nil
}

func (f *flowServer) callFlow(t *testing.T, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	if f.responses == nil {
		f.responses = map[string]string{}
	}
	f.responses[devicesURL] = devicesJSON
	c := connectWith(t, kentik.Config{HTTPClient: &http.Client{Transport: f}})
	var req mcp.CallToolRequest
	req.Params.Name = tool
	req.Params.Arguments = args
	res, err := c.CallTool(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func dimension(query map[string]any) string { return query["dimension"].([]any)[0].(string) }

func checkContains(t *testing.T, got string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("missing %q in:\n%s", w, got)
		}
	}
}

func checkAbsent(t *testing.T, got string, unwanted ...string) {
	t.Helper()
	for _, w := range unwanted {
		if strings.Contains(got, w) {
			t.Errorf("unexpected %q in:\n%s", w, got)
		}
	}
}

func port(direction string, device int, name string, id int, bps float64) map[string]any {
	p := fmt.Sprintf("%s (%d)", name, id)
	return map[string]any{
		direction + "_port": p, "i_device_id": device, "key": fmt.Sprintf("%s ---- d%d ---- %d", p, device, device),
		"avg_bits_per_sec": bps / 2, "p95th_bits_per_sec": bps, "max_bits_per_sec": bps * 1.5,
	}
}

func TestCapacityPlan(t *testing.T) {
	newServer := func() *flowServer {
		return &flowServer{
			fakeKentik: fakeKentik{responses: map[string]string{interfacesURL: `{"interfaces":[
				{"deviceId":"1","snmpId":"5","snmpSpeed":10000,"interfaceDescription":"et-0","snmpAlias":"Arelion"},
				{"deviceId":"2","snmpId":"5","snmpSpeed":100000},
				{"deviceId":"1","snmpId":"7","snmpSpeed":0}]}`}},
			rows: func(q map[string]any) []map[string]any {
				if dimension(q) == "InterfaceID_src" {
					return []map[string]any{port("input", 2, "big : pni", 5, 9e9), port("input", 1, "small : transit (a)", 5, 1e9), port("input", 1, "--- : ---", 0, 99e9)}
				}
				return []map[string]any{port("output", 1, "small : transit (a)", 5, 9e9), port("output", 1, "odd : x", 7, 5e9)}
			},
		}
	}

	got := text(t, newServer().callFlow(t, "kentik_capacity_plan", nil))
	checkContains(t, got,
		"| small : transit (a) (5) ---- d1 ---- 1 | 10.00 Gbps | 1.00 Gbps | 9.00 Gbps | 90.0% |",
		"| big : pni (5) ---- d2 ---- 2 | 100.00 Gbps | 9.00 Gbps | 0.00 bps | 9.0% |",
		"| odd : x (7) ---- d1 ---- 1 | ? | 0.00 bps | 5.00 Gbps | ? |",
		"does not know the speed of 1 interfaces")
	checkAbsent(t, got, "--- : ---", "Warning")
	if strings.Index(got, "small") > strings.Index(got, "big") {
		t.Errorf("not sorted by utilization:\n%s", got)
	}

	got = text(t, newServer().callFlow(t, "kentik_capacity_plan", map[string]any{"utilization_threshold": 80}))
	checkContains(t, got, "small", "left out")
	checkAbsent(t, got, "big", "odd")

	got = text(t, newServer().callFlow(t, "kentik_capacity_plan", map[string]any{"utilization_threshold": 80, "utilization_basis": "avg"}))
	checkContains(t, got, "No interfaces match")

	got = text(t, newServer().callFlow(t, "kentik_capacity_plan", map[string]any{"interface_description_filter": "ARELION"}))
	checkContains(t, got, "small")
	checkAbsent(t, got, "big", "odd")

	// Without speeds, there still is the traffic, but no threshold.
	s := newServer()
	delete(s.responses, interfacesURL)
	res := s.callFlow(t, "kentik_capacity_plan", nil)
	if res.IsError {
		t.Errorf("error: %s", text(t, res))
	}
	checkContains(t, text(t, res), "small", "utilization is unknown")
	if res := s.callFlow(t, "kentik_capacity_plan", map[string]any{"utilization_threshold": 80}); !res.IsError {
		t.Errorf("threshold without speeds: %s", text(t, res))
	}

	failed := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, topXURL: `{"error":"overloaded"}`}}
	if res := failed.call(t, "kentik_capacity_plan", nil); !res.IsError || !strings.Contains(text(t, res), "overloaded") {
		t.Errorf("error hidden: %s", text(t, res))
	}

	s = newServer()
	s.rows = func(map[string]any) []map[string]any {
		var rows []map[string]any
		for i := range 250 {
			rows = append(rows, port("input", 1, "p", i+1, 1))
		}
		return rows
	}
	checkContains(t, text(t, s.callFlow(t, "kentik_capacity_plan", nil)), "only the 250 interfaces")

	for _, args := range []map[string]any{
		{"utilization_basis": "median"}, {"utilization_threshold": "high"}, {"lookback_seconds": -5},
	} {
		if res := newServer().callFlow(t, "kentik_capacity_plan", args); !res.IsError {
			t.Errorf("no error for %v", args)
		}
	}
}

func TestInterfaceCounterDirections(t *testing.T) {
	for direction, want := range map[string]string{"in": "InterfaceID_src", "out": "InterfaceID_dst"} {
		s := &flowServer{rows: func(map[string]any) []map[string]any { return nil }}
		s.callFlow(t, "kentik_get_interface_counters", map[string]any{"direction": direction})
		if len(s.queries) != 1 || dimension(s.queries[0]) != want {
			t.Errorf("%s: queried %v, want %s", direction, s.queries, want)
		}
	}
}

func TestQueryChanges(t *testing.T) {
	row := func(key string, bps float64) map[string]any {
		return map[string]any{"key": key, "avg_bits_per_sec": bps}
	}
	now := []map[string]any{row("up|x", 3e9), row("same", 1e9), row("fresh", 5e8)}
	then := []map[string]any{row("up|x", 1e9), row("same", 1e9), row("lost", 4e9)}
	newServer := func() *flowServer {
		return &flowServer{rows: func(q map[string]any) []map[string]any {
			current := q["ending_time"] == "2025-03-08 12:00:00"
			switch {
			case dimension(q) == "Traffic" && current:
				return []map[string]any{row("Total", 5e9)}
			case dimension(q) == "Traffic":
				return []map[string]any{row("Total", 10e9)}
			case current:
				return now
			}
			return then
		}}
	}
	args := map[string]any{"dimension": "AS_dst", "ending_time": "2025-03-08 12:00:00", "port": 443}

	s := newServer()
	got := text(t, s.callFlow(t, "kentik_query_changes", args))
	checkContains(t, got,
		"Current: 2025-03-08 11:00 to 2025-03-08 12:00 UTC, avg 5.00 Gbps",
		"Baseline: 2025-03-01 11:00 to 2025-03-01 12:00 UTC, avg 10.00 Gbps",
		"-5.00 Gbps (-50.0%)",
		`| up\|x | 1.00 Gbps | 3.00 Gbps | +2.00 Gbps | +200.0% |  |`,
		"| lost | 4.00 Gbps | 0.00 bps | -4.00 Gbps | -100.0% | gone |",
		"| fresh | 0.00 bps | 500.00 Mbps | +500.00 Mbps | n/a | new |")
	if !(strings.Index(got, "| lost") < strings.Index(got, "| up") && strings.Index(got, "| up") < strings.Index(got, "| fresh")) {
		t.Errorf("not sorted by change:\n%s", got)
	}
	if len(s.queries) != 4 {
		t.Errorf("%d queries", len(s.queries))
	}
	for _, q := range s.queries {
		if q["lookback_seconds"] != 0.0 || q["filters_obj"] == nil {
			t.Errorf("wrong query: %v", q)
		}
	}

	limited := map[string]any{"limit": 1}
	for k, v := range args {
		limited[k] = v
	}
	checkContains(t, text(t, newServer().callFlow(t, "kentik_query_changes", limited)), "3 smaller changes")

	// With more keys than Kentik returns, missing ones may not be new.
	for i := range 250 {
		then = append(then, row(fmt.Sprint("k", i), 1))
	}
	got = text(t, newServer().callFlow(t, "kentik_query_changes", args))
	checkContains(t, got, "| fresh | ? | 500.00 Mbps | +500.00 Mbps | ? | not in baseline top |", "| gone |", "upper bounds")

	// The total is told apart from a query by the same dimension.
	traffic := map[string]any{"dimension": "Traffic", "ending_time": args["ending_time"]}
	checkContains(t, text(t, newServer().callFlow(t, "kentik_query_changes", traffic)),
		"avg 5.00 Gbps", "| Total | 10.00 Gbps | 5.00 Gbps |")

	then = nil
	checkContains(t, text(t, newServer().callFlow(t, "kentik_query_changes", args)), "may not be a real change")

	for _, bad := range []map[string]any{
		{}, {"dimension": ","},
		{"dimension": "AS_dst", "metric": "unique_src_ip"},
		{"dimension": "AS_dst", "ending_time": "yesterday"},
		{"dimension": "AS_dst", "ending_time": "2999-01-01 00:00:00"},
		{"dimension": "AS_dst", "window_seconds": 7200, "offset_seconds": 3600},
	} {
		s := newServer()
		if res := s.callFlow(t, "kentik_query_changes", bad); !res.IsError || len(s.queries) != 0 {
			t.Errorf("no error for %v", bad)
		}
	}
}

func TestQueryTimeSeries(t *testing.T) {
	const start = int64(1741435200000) // 2025-03-08 12:00
	row := func(key string, values ...float64) map[string]any {
		var points []any
		for i, v := range values {
			points = append(points, []any{start + int64(i)*60000, v, 60})
		}
		r := map[string]any{"key": key, "avg_bits_per_sec": 2e9, "timeSeries": map[string]any{}}
		if points != nil {
			r["timeSeries"] = map[string]any{"both_bits_per_sec": map[string]any{"flow": points}}
		}
		return r
	}
	newServer := func(rows ...map[string]any) *flowServer {
		return &flowServer{rows: func(map[string]any) []map[string]any { return rows }}
	}

	s := newServer(row("a", 1e9, 9e9, 2e9, 4e9), row("b", 1e6), row("rest"))
	got := text(t, s.callFlow(t, "kentik_query_timeseries", nil))
	checkContains(t, got,
		"| 1 | a | 2.00 Gbps | 9.00 Gbps | 2025-03-08 12:01:00 |",
		"| 2025-03-08 12:00:00 | 1.00 Gbps | 1.00 Mbps |",
		"| 2025-03-08 12:01:00 | 9.00 Gbps | - |")
	checkAbsent(t, got, "rest", "average of")
	q := s.queries[0]
	if dimension(q) != "Traffic" || q["starting_time"] == nil || !strings.Contains(fmt.Sprint(q["aggregates"]), "raw:true") {
		t.Errorf("wrong query: %v", q)
	}

	got = text(t, newServer(row("a", 1e9, 9e9, 2e9, 4e9)).callFlow(t, "kentik_query_timeseries", map[string]any{"max_points": 2}))
	checkContains(t, got, "average of 2m0s", "| 2025-03-08 12:00:00 | 5.00 Gbps |", "| 2025-03-08 12:02:00 | 3.00 Gbps |", "| 9.00 Gbps | 2025-03-08 12:01:00 |")

	got = text(t, newServer(row("a", 1), row("b", 2)).callFlow(t, "kentik_query_timeseries", map[string]any{"topx": 1}))
	checkAbsent(t, got, "| b |")

	// Intervals without a point count as no traffic.
	gap := row("a", 6e9, 0, 0, 2e9)
	flow := gap["timeSeries"].(map[string]any)["both_bits_per_sec"].(map[string]any)
	points := flow["flow"].([]any)
	flow["flow"] = []any{points[0], points[3]}
	got = text(t, newServer(gap).callFlow(t, "kentik_query_timeseries", map[string]any{"max_points": 2}))
	checkContains(t, got, "| 2025-03-08 12:00:00 | 3.00 Gbps |", "| 2025-03-08 12:02:00 | 1.00 Gbps |")

	s = newServer(row("a", 1))
	s.callFlow(t, "kentik_query_timeseries", map[string]any{"lookback_seconds": 0, "starting_time": "2025-03-08 12:00:00", "ending_time": "2025-03-08 13:00:00"})
	if q := s.queries[0]; q["lookback_seconds"] != 0.0 || q["starting_time"] != "2025-03-08 12:00:00" || q["ending_time"] != "2025-03-08 13:00:00" {
		t.Errorf("wrong query: %v", q)
	}

	if res := newServer(row("a")).callFlow(t, "kentik_query_timeseries", nil); !res.IsError {
		t.Error("no error without time series")
	}
	for _, bad := range []map[string]any{
		{"ending_time": "2025-03-08 13:00:00"},
		{"starting_time": "2025-03-08 13:00:00", "ending_time": "2025-03-08 12:00:00"},
		{"metric": "fps"}, {"topx": 11}, {"max_points": 1.5},
	} {
		s := newServer()
		if res := s.callFlow(t, "kentik_query_timeseries", bad); !res.IsError || len(s.queries) != 0 {
			t.Errorf("no error for %v", bad)
		}
	}
}

func TestPlansAndMonitors(t *testing.T) {
	for _, tt := range []struct {
		tool string
		args map[string]any
		want string
	}{
		{"kentik_list_capacity_plans", nil, capacityPlanURL + "/summary"},
		{"kentik_get_capacity_plan", map[string]any{"plan_id": "a/b"}, capacityPlanURL + "/a%2Fb"},
		{"kentik_list_bgp_monitors", nil, "GET " + bgpURL + "/monitors"},
		{"kentik_get_bgp_monitor", map[string]any{"monitor_id": "7"}, "GET " + bgpURL + "/monitors/7"},
	} {
		f := &fakeKentik{responses: map[string]string{tt.want: `{"invalidCount":2}`}}
		res := f.call(t, tt.tool, tt.args)
		if res.IsError || !slices.Equal(f.requests, []string{tt.want}) {
			t.Errorf("%s: %v: %s", tt.tool, f.requests, text(t, res))
		}
		if strings.Contains(tt.tool, "list") {
			checkContains(t, text(t, res), "could not return 2")
		}
	}
	f := &fakeKentik{}
	if res := f.call(t, "kentik_get_capacity_plan", map[string]any{"plan_id": "summary"}); !res.IsError || len(f.requests) != 0 {
		t.Error("summary accepted as a plan ID")
	}
}

func TestBGPMetrics(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{"POST " + bgpURL + "/metrics": `{"metrics":[
		{"timestamp":"2025-03-08T12:10:00Z","nlri":{"prefix":"192.0.2.0/24"},"reachability":98.5},
		{"timestamp":"2025-03-08T12:05:00Z","nlri":{"prefix":"192.0.2.0/24"},"reachability":0},
		{"timestamp":"2025-03-08T12:00:00Z","nlri":{"prefix":"192.0.2.0/24"},"reachability":100},
		{"timestamp":"2025-03-08T12:00:00Z","nlri":{"prefix":"192.0.2.0/24"},"pathChanges":0},
		{"timestamp":"2025-03-08T12:05:00Z","nlri":{"prefix":"192.0.2.0/24"},"pathChanges":7}]}`}}
	got := text(t, f.call(t, "kentik_get_bgp_metrics", map[string]any{"prefix": "192.0.2.9/24", "end_time": "2025-03-08T13:00:00+01:00"}))
	checkContains(t, got,
		"| 192.0.2.0/24 | 98.5% | 0.0% | 2025-03-08 12:05 | 7 | 2025-03-08 12:05 |",
		"| 2025-03-08 12:05 | 192.0.2.0/24 | 100.0% | 0.0% |",
		"| 2025-03-08 12:10 | 192.0.2.0/24 | 0.0% | 98.5% |")
	checkContains(t, f.bodies[0], `"startTime":"2025-03-07T12:00:00Z"`, `"endTime":"2025-03-08T12:00:00Z"`,
		`"target":{"afi":"AFI_IP4","safi":"SAFI_UNICAST","prefix":"192.0.2.0/24"}`)

	checkContains(t, got, "Reachability at end")

	one := &fakeKentik{responses: map[string]string{"POST " + bgpURL + "/metrics": `{"metrics":[{"nlri":{"prefix":"192.0.2.0/24"},"pathChanges":1}]}`}}
	got = text(t, one.call(t, "kentik_get_bgp_metrics", map[string]any{"prefix": "192.0.2.0/24"}))
	checkContains(t, got, "not enough data")
	checkAbsent(t, got, "did not change")

	f.call(t, "kentik_get_bgp_metrics", map[string]any{"prefix": "2001:db8::/32"})
	checkContains(t, f.bodies[1], "AFI_IP6", "2001:db8::/32")

	for _, bad := range []map[string]any{
		{}, {"prefix": "192.0.2.1"}, {"prefix": "10.0.0.0/14"}, {"prefix": "192.0.2.0/24", "end_time": "now"},
		{"prefix": "192.0.2.0/24", "start_time": "2025-03-08T13:00:00Z", "end_time": "2025-03-08T12:00:00Z"},
		{"prefix": "192.0.2.0/24", "include_covered": "maybe"},
	} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_get_bgp_metrics", bad); !res.IsError || len(f.requests) != 0 {
			t.Errorf("no error for %v", bad)
		}
	}
}

// bgpServer answers requests for routes by their time.
type bgpServer map[string]string

func (b bgpServer) RoundTrip(r *http.Request) (*http.Response, error) {
	var req struct{ Time string }
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(b[req.Time])), Request: r}, nil
}

func TestBGPRoutes(t *testing.T) {
	route := func(peer string, origin int, path, rpki string) string {
		p, _ := json.Marshal(strings.Fields(path))
		return fmt.Sprintf(`{"nlri":{"prefix":"192.0.2.0/24"},"originAsn":%d,"asPath":%s,"rpkiStatus":"RPKI_STATUS_%s","vantagePoint":{"collector":"c","peerIp":"%s"}}`, origin, p, rpki, peer)
	}
	b := bgpServer{
		"2025-03-08T12:00:00Z": `{"asNames":{"64500":"Ours","64666":"Evil"},"routes":[` + strings.Join([]string{
			route("1", 64500, "1 2 64500 64500", "VALID"), route("2", 64666, "9 64666", "INVALID"), route("3", 64500, "64500", "VALID")}, ",") + `]}`,
		"2025-03-07T12:00:00Z": `{"routes":[` + strings.Join([]string{
			route("1", 64500, "1 2 64500", "VALID"), route("2", 64500, "9 2 64500", "VALID"), route("4", 64500, "4 64500", "VALID")}, ",") + `]}`,
		"2025-03-06T12:00:00Z": `{}`,
		// The same routes of one vantage point in another order.
		"2025-03-05T12:00:00Z": `{"routes":[` + route("1", 64500, "1 64500", "VALID") + "," + route("1", 64500, "2 64500", "VALID") + `]}`,
		"2025-03-04T12:00:00Z": `{"routes":[` + route("1", 64500, "2 64500", "VALID") + "," + route("1", 64500, "1 64500", "VALID") + `]}`,
	}
	call := func(args map[string]any) *mcp.CallToolResult {
		c := connectWith(t, kentik.Config{HTTPClient: &http.Client{Transport: b}})
		var req mcp.CallToolRequest
		req.Params.Name = "kentik_get_bgp_routes"
		req.Params.Arguments = args
		res, err := c.CallTool(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	args := map[string]any{"prefix": "192.0.2.0/24", "time": "2025-03-08T12:00:00Z"}
	checkContains(t, text(t, call(args)),
		"| AS64500 Ours | 2 |", "| AS64666 Evil | 1 |", "| AS2 | 1 |", "| AS9 | 1 |", "| none | 1 |", "| 1 2 64500 | 1 |", "valid | 2 |")

	args["compare_time"] = "2025-03-07T12:00:00Z"
	// Prepending alone is not a path change.
	checkContains(t, text(t, call(args)), "Origin changed: 1", "Path changed: 1", "New routes: 1", "Lost routes: 1", "| AS64500 Ours | 2 | 3 |")

	args["time"], args["compare_time"] = "2025-03-07T12:00:00Z", "2025-03-06T12:00:00Z"
	checkContains(t, text(t, call(args)), "New routes: 3")
	args["time"], args["compare_time"] = "2025-03-05T12:00:00Z", "2025-03-04T12:00:00Z"
	checkContains(t, text(t, call(args)), "None.")
	args["compare_time"] = "2025-03-09T12:00:00Z"
	if res := call(args); !res.IsError {
		t.Error("no error for a later compare_time")
	}
	checkContains(t, text(t, call(map[string]any{"prefix": "192.0.2.0/24", "time": "2025-03-06T12:00:00Z"})), "No vantage point")
}
