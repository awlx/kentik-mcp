package tools_test

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	grpcHost = "https://grpc.api.kentik.com"

	devicesURL    = "GET " + grpcHost + "/device/v202504beta2/device"
	interfacesURL = "GET " + grpcHost + "/interface/v202108alpha1/interfaces"
	labelsURL     = "GET " + grpcHost + "/label/v202210/labels"
	alertsURL     = "POST " + grpcHost + "/v202505/alerts"
	policiesURL   = "POST " + grpcHost + "/v202505/policies/list"
	topXURL       = "POST https://api.kentik.com/api/v5/query/topXdata"
	queryURL      = "POST https://api.kentik.com/api/v5/query/url"

	devicesJSON = `{"devices":[
		{"id":"1","deviceName":"edge1","deviceSubtype":"router","deviceStatus":"V","deviceSnmpIp":"192.0.2.1","site":{"siteName":"AMS"},"labels":[{"name":"border"}]},
		{"id":"2","deviceName":"core1","deviceSubtype":"router","deviceStatus":"V","site":{"siteName":"FRA"},"labels":[]},
		{"id":"3","deviceName":"old1","deviceSubtype":"router","deviceStatus":"D","site":{"siteName":"AMS"},"labels":[{"name":"border"}]}]}`
)

// fakeKentik answers requests by "METHOD URL" and records them. Like the real
// API, it rejects flow queries that do not name devices.
type fakeKentik struct {
	responses map[string]string
	requests  []string
	bodies    []string
}

func (f *fakeKentik) RoundTrip(r *http.Request) (*http.Response, error) {
	key := r.Method + " " + r.URL.String()
	body := ""
	if r.Body != nil {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		body = string(b)
	}
	f.requests = append(f.requests, key)
	f.bodies = append(f.bodies, body)

	status := http.StatusOK
	resp, ok := f.responses[key]
	if !ok {
		status, resp = http.StatusNotFound, "no response for "+key
	}
	if (key == topXURL || key == queryURL) && !strings.Contains(body, `"device_name":"`) {
		status, resp = http.StatusBadRequest, `{"error":"The device_name is required"}`
	}
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(resp)),
		Request:    r,
	}, nil
}

func (f *fakeKentik) call(t *testing.T, tool string, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	c := connectWith(t, kentik.Config{
		Email: "user@example.com", APIToken: "test", HTTPClient: &http.Client{Transport: f},
	})
	var req mcp.CallToolRequest
	req.Params.Name = tool
	req.Params.Arguments = args
	res, err := c.CallTool(t.Context(), req)
	if err != nil {
		t.Fatalf("call %s: %v", tool, err)
	}
	return res
}

func text(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	var parts []string
	for _, c := range res.Content {
		tc, ok := c.(mcp.TextContent)
		if !ok {
			t.Fatalf("unexpected content %T", c)
		}
		parts = append(parts, tc.Text)
	}
	return strings.Join(parts, "\n")
}

func TestRequests(t *testing.T) {
	const topX = `{"results":[{"data":[]}]}`
	query := map[string]any{"metric": "bytes", "dimension": "AS_dst"}
	tests := []struct {
		tool string
		args map[string]any
		want []string
	}{
		{"kentik_list_devices", nil, []string{devicesURL}},
		{"kentik_search_devices", nil, []string{devicesURL}},
		{"kentik_get_device", map[string]any{"device_id": "1"}, []string{devicesURL + "/1"}},
		{"kentik_get_device", map[string]any{"device_id": "1/../2"}, []string{devicesURL + "/1%2F..%2F2"}},
		{"kentik_list_interfaces", map[string]any{"device_id": "1"}, []string{interfacesURL + "?filters.deviceIds=1", devicesURL + "/1"}},
		{"kentik_list_all_interfaces", nil, []string{devicesURL, interfacesURL}},
		{"kentik_get_interface", map[string]any{"device_id": "1", "interface_id": "9"}, []string{interfacesURL + "/9"}},
		{"kentik_list_labels", nil, []string{labelsURL}},
		{"kentik_get_label", map[string]any{"label_id": "5"}, []string{labelsURL}},
		{"kentik_list_sites", nil, []string{"GET " + grpcHost + "/site/v202509/sites"}},
		{"kentik_get_site", map[string]any{"site_id": "5"}, []string{"GET " + grpcHost + "/site/v202509/sites/5"}},
		{"kentik_list_users", nil, []string{"GET " + grpcHost + "/user/v202211/users"}},
		{"kentik_get_user", map[string]any{"user_id": "5"}, []string{"GET " + grpcHost + "/user/v202211/users/5"}},
		{"kentik_list_tags", nil, []string{"GET " + grpcHost + "/flow_tag/v202404alpha1/tag"}},
		{"kentik_get_tag", map[string]any{"tag_id": "5"}, []string{"GET " + grpcHost + "/flow_tag/v202404alpha1/tag/5"}},
		{"kentik_get_synthetic_test", map[string]any{"test_id": "../x"}, []string{"GET " + grpcHost + "/synthetics/v202309/tests/..%2Fx"}},
		{"kentik_get_synthetic_agent", map[string]any{"agent_id": "../x"}, []string{"GET " + grpcHost + "/synthetics/v202309/agents/..%2Fx"}},
		{"kentik_list_alerts", nil, []string{alertsURL}},
		{"kentik_investigate_alert", map[string]any{"alert_id": "a/b"}, []string{"GET " + grpcHost + "/v202505/alerts/a%2Fb"}},

		// Flow queries have no V6 API.
		{"kentik_query_data", query, []string{devicesURL, topXURL}},
		{"kentik_query_compare", query, []string{devicesURL, topXURL, topXURL}},
		{"kentik_query_url", query, []string{devicesURL, queryURL}},
		{"kentik_query_toptalkers", map[string]any{"rank_by": "dst_asn", "device_label": "border"}, []string{devicesURL, topXURL}},
		{"kentik_compare_sites", map[string]any{"sites": "AMS", "dimension": "AS_dst"}, []string{devicesURL, topXURL}},
		{"kentik_capacity_plan", nil, []string{devicesURL, topXURL, topXURL, interfacesURL}},
		{"kentik_get_interface_counters", map[string]any{"direction": "in"}, []string{devicesURL, topXURL}},
	}
	for _, tt := range tests {
		t.Run(tt.tool, func(t *testing.T) {
			f := &fakeKentik{responses: map[string]string{}}
			for _, u := range tt.want {
				f.responses[u] = `{}`
			}
			f.responses[devicesURL] = devicesJSON
			f.responses[interfacesURL+"/9"] = `{"interface":{"id":"9","deviceId":"1"}}`
			f.responses[labelsURL] = `{"labels":[{"id":"5"}]}`
			f.responses["GET "+grpcHost+"/v202505/alerts/a%2Fb"] = `{"alert":{"id":"a/b"}}`
			f.responses[topXURL] = topX

			res := f.call(t, tt.tool, tt.args)
			if res.IsError {
				t.Errorf("tool error: %s", text(t, res))
			}
			if !slices.Equal(f.requests, tt.want) {
				t.Errorf("requests:\n got %v\nwant %v", f.requests, tt.want)
			}
		})
	}
}

func TestSearchDevices(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON}}
	got := text(t, f.call(t, "kentik_search_devices", map[string]any{
		"site_filter": "ams", "label_filter": "BORDER", "type_filter": "router",
	}))
	if !strings.Contains(got, "192.0.2.1") || !strings.Contains(got, "Matched: 1 devices") {
		t.Errorf("unexpected result:\n%s", got)
	}
}

// TestQueryDeviceShortcuts checks that the site and label shortcuts limit
// queries to the active devices that match.
func TestQueryDeviceShortcuts(t *testing.T) {
	for param, value := range map[string]string{"site_name": "ams", "device_label": "border"} {
		t.Run(param, func(t *testing.T) {
			f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, topXURL: `{"results":[{"data":[]}]}`}}
			f.call(t, "kentik_query_toptalkers", map[string]any{"rank_by": "dst_ip", param: value})
			body := f.bodies[len(f.bodies)-1]
			if !strings.Contains(body, `"device_name":"edge1"`) || !strings.Contains(body, `"all_selected":false`) {
				t.Errorf("query not limited to edge1: %s", body)
			}
		})
	}
}

func TestListAllInterfaces(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{
		devicesURL:    devicesJSON,
		interfacesURL: `{"interfaces":[{"id":"9","deviceId":"1"},{"id":"10","deviceId":"1"},{"id":"11","deviceId":"3"}]}`,
	}}
	var got []struct {
		DeviceName string `json:"device_name"`
		Interfaces []struct {
			ID string `json:"id"`
		} `json:"interfaces"`
	}
	if err := json.Unmarshal([]byte(text(t, f.call(t, "kentik_list_all_interfaces", nil))), &got); err != nil {
		t.Fatal(err)
	}
	// Inactive old1 is left out; core1 has no interfaces.
	if len(got) != 2 || got[0].DeviceName != "edge1" || len(got[0].Interfaces) != 2 ||
		got[1].DeviceName != "core1" || got[1].Interfaces == nil || len(got[1].Interfaces) != 0 {
		t.Errorf("unexpected result: %+v", got)
	}
}

func TestGetInterfaceWrongDevice(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{interfacesURL + "/9": `{"interface":{"id":"9","deviceId":"1"}}`}}
	if res := f.call(t, "kentik_get_interface", map[string]any{"device_id": "2", "interface_id": "9"}); !res.IsError {
		t.Error("got interface of another device")
	}
}

func TestGetLabel(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{labelsURL: `{"labels":[{"id":"1","name":"one"},{"id":"2","name":"two"}]}`}}
	if got := text(t, f.call(t, "kentik_get_label", map[string]any{"label_id": "2"})); !strings.Contains(got, `"two"`) || strings.Contains(got, `"one"`) {
		t.Errorf("unexpected label: %s", got)
	}
	if res := f.call(t, "kentik_get_label", map[string]any{"label_id": "3"}); !res.IsError {
		t.Error("no error for unknown label")
	}
}

func TestInvalidIDs(t *testing.T) {
	for _, id := range []string{"", " ", ".", ".."} {
		for tool, arg := range map[string]string{
			"kentik_list_interfaces": "device_id", "kentik_get_device": "device_id",
			"kentik_get_site": "site_id", "kentik_get_synthetic_test": "test_id",
		} {
			f := &fakeKentik{}
			if res := f.call(t, tool, map[string]any{arg: id}); !res.IsError || len(f.requests) != 0 {
				t.Errorf("%s accepted %q: %v", tool, id, f.requests)
			}
		}
	}
}

func TestListInterfacesUnknownDevice(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{interfacesURL + "?filters.deviceIds=99": `{"interfaces":[]}`}}
	if res := f.call(t, "kentik_list_interfaces", map[string]any{"device_id": "99"}); !res.IsError {
		t.Error("no error for unknown device")
	}
}

func TestSearchInactiveDevices(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON}}
	if got := text(t, f.call(t, "kentik_search_devices", map[string]any{"active_only": false})); !strings.Contains(got, "old1") {
		t.Errorf("inactive device missing:\n%s", got)
	}
}

// TestUnresolvedDevices checks that no tool queries all devices when its site
// or label cannot be resolved.
func TestUnresolvedDevices(t *testing.T) {
	tools := map[string]map[string]any{
		"kentik_query_data":             {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_compare":          {"dimension": "AS_dst"},
		"kentik_query_toptalkers":       {"rank_by": "dst_ip"},
		"kentik_capacity_plan":          {},
		"kentik_query_changes":          {"dimension": "AS_dst"},
		"kentik_query_timeseries":       {},
		"kentik_get_interface_counters": {},
	}
	for name, responses := range map[string]map[string]string{
		"no match":   {devicesURL: devicesJSON, topXURL: `{"results":[{"data":[]}]}`},
		"API failed": {topXURL: `{"results":[{"data":[]}]}`},
	} {
		for tool, args := range tools {
			for _, param := range []string{"site_name", "device_label"} {
				f := &fakeKentik{responses: responses}
				args := maps.Clone(args)
				args[param] = "typo"
				res := f.call(t, tool, args)
				if !res.IsError || slices.Contains(f.requests, topXURL) {
					t.Errorf("%s: %s with bad %s ran a query", name, tool, param)
				}
			}
		}
	}
}

// TestDeviceSelection checks which devices each flow query tool queries.
func TestDeviceSelection(t *testing.T) {
	tools := map[string]map[string]any{
		"kentik_query_data":             {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_compare":          {"dimension": "AS_dst"},
		"kentik_query_url":              {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_toptalkers":       {"rank_by": "dst_ip"},
		"kentik_capacity_plan":          {},
		"kentik_query_changes":          {"dimension": "AS_dst"},
		"kentik_query_timeseries":       {},
		"kentik_get_interface_counters": {},
	}
	const (
		all   = `"device_name":"edge1,core1"` // the active devices
		edge1 = `"device_name":"edge1"`
	)
	tests := []struct {
		name string
		args map[string]any
		want string // in the body of each query, or empty for an error
	}{
		{"default", nil, all},
		{"null arguments", map[string]any{"all_selected": nil, "site_name": nil}, all},
		{"all", map[string]any{"all_selected": true}, all},
		{"all, as string", map[string]any{"all_selected": "true"}, all},
		{"device", map[string]any{"device_name": "edge1"}, edge1},
		{"device, not all", map[string]any{"device_name": "edge1", "all_selected": false}, edge1},
		{"device, all", map[string]any{"device_name": "edge1", "all_selected": true}, edge1},
		{"site, not all", map[string]any{"site_name": "ams", "all_selected": false}, edge1},

		{"not all", map[string]any{"all_selected": false}, ""},
		{"not all, as string", map[string]any{"all_selected": "false"}, ""},
		{"invalid all", map[string]any{"all_selected": "nope"}, ""},
		{"numeric site", map[string]any{"site_name": 7}, ""},
		{"numeric label", map[string]any{"device_label": 7}, ""},
		{"numeric device", map[string]any{"device_name": 7}, ""},
	}
	for tool, base := range tools {
		for _, tt := range tests {
			t.Run(tool+"/"+tt.name, func(t *testing.T) {
				f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, topXURL: `{"results":[{"data":[]}]}`, queryURL: `{}`}}
				args := maps.Clone(base)
				maps.Copy(args, tt.args)
				res := f.call(t, tool, args)
				if res.IsError != (tt.want == "") {
					t.Errorf("error: %t: %s", res.IsError, text(t, res))
				}
				queries := 0
				for i, req := range f.requests {
					if req != topXURL && req != queryURL {
						continue
					}
					queries++
					body := f.bodies[i]
					if !strings.Contains(body, tt.want) {
						t.Errorf("wrong devices: %s", body)
					}
				}
				if (queries == 0) != (tt.want == "") {
					t.Errorf("ran %d queries", queries)
				}
			})
		}
	}
}

// TestFilters checks that filters are applied, or else are an error.
func TestFilters(t *testing.T) {
	tools := map[string]map[string]any{
		"kentik_query_data":       {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_compare":    {"dimension": "AS_dst"},
		"kentik_query_url":        {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_toptalkers": {"rank_by": "dst_ip"},
		"kentik_query_changes":    {"dimension": "AS_dst"},
		"kentik_query_timeseries": {},
		"kentik_compare_sites":    {"sites": "AMS", "dimension": "AS_dst"},
	}
	tests := []struct {
		name string
		args map[string]any
		want string // in the body of each query, or empty for an error
	}{
		{"string", map[string]any{"port": "443"}, `"filterField":"l4_dst_port","filterValue":"443"`},
		{"number", map[string]any{"port": 443}, `"filterField":"l4_dst_port","filterValue":"443"`},
		{"large number", map[string]any{"dst_as": 4200000000}, `"filterField":"dst_as","filterValue":"4200000000"`},
		{"address", map[string]any{"src_ip": "192.0.2.1"}, `"filterField":"inet_src_addr","filterValue":"192.0.2.1","operator":"ILIKE"`},
		{"list", map[string]any{"port": "80, 443"}, `"connector":"Any","filters":[{"filterField":"l4_dst_port","filterValue":"80","operator":"="},{"filterField":"l4_dst_port","filterValue":"443"`},
		{"JSON", map[string]any{"filters_json": `{"filterGroups":[{"x":1}]}`}, `"filterGroups":[{"x":1}]`},
		{"null", map[string]any{"port": nil}, `"all_selected"`},

		{"array", map[string]any{"port": []int{80, 443}}, ""},
		{"boolean", map[string]any{"port": true}, ""},
		{"no values", map[string]any{"port": ","}, ""},
		{"invalid JSON", map[string]any{"filters_json": "{"}, ""},
		{"JSON without groups", map[string]any{"filters_json": `{"filters":[]}`}, ""},
		{"JSON object", map[string]any{"filters_json": map[string]any{}}, ""},
	}
	for tool, base := range tools {
		for _, tt := range tests {
			t.Run(tool+"/"+tt.name, func(t *testing.T) {
				f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, topXURL: `{"results":[{"data":[]}]}`, queryURL: `{}`}}
				args := maps.Clone(base)
				maps.Copy(args, tt.args)
				res := f.call(t, tool, args)
				if res.IsError != (tt.want == "") {
					t.Errorf("error: %t: %s", res.IsError, text(t, res))
				}
				queries := 0
				for i, req := range f.requests {
					if req != topXURL && req != queryURL {
						continue
					}
					queries++
					if !strings.Contains(f.bodies[i], tt.want) {
						t.Errorf("missing %s in query: %s", tt.want, f.bodies[i])
					}
				}
				if (queries == 0) != (tt.want == "") {
					t.Errorf("ran %d queries", queries)
				}
			})
		}
	}
}

func TestNumericNameFilters(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{
		devicesURL: devicesJSON,
		topXURL:    `{"results":[{"data":[{"key":"pni 7","avg_bits_per_sec":1},{"key":"transit","avg_bits_per_sec":1}]}]}`,
	}}
	got := text(t, f.call(t, "kentik_search_devices", map[string]any{"name_filter": 1}))
	if !strings.Contains(got, "Matched: 2 devices") {
		t.Errorf("unexpected devices:\n%s", got)
	}
	if got := text(t, f.call(t, "kentik_search_devices", map[string]any{"name_filter": 7})); !strings.Contains(got, "Matched: 0 devices") {
		t.Errorf("name filter ignored:\n%s", got)
	}
	for _, tool := range []string{"kentik_capacity_plan", "kentik_get_interface_counters"} {
		got := text(t, f.call(t, tool, map[string]any{"interface_description_filter": 7}))
		if !strings.Contains(got, "pni 7") || strings.Contains(got, "transit") {
			t.Errorf("%s: description filter ignored:\n%s", tool, got)
		}
		if res := f.call(t, tool, map[string]any{"interface_description_filter": true}); !res.IsError {
			t.Errorf("%s: no error for invalid filter", tool)
		}
	}
}

// TestNoDevicesToQuery checks that there is no query if finding all devices
// fails or finds none.
func TestNoDevicesToQuery(t *testing.T) {
	for _, devices := range []string{`{"devices":[]}`, strings.ReplaceAll(devicesJSON, `"V"`, `"D"`), "not JSON"} {
		f := &fakeKentik{responses: map[string]string{devicesURL: devices, topXURL: `{"results":[{"data":[]}]}`}}
		if res := f.call(t, "kentik_query_toptalkers", map[string]any{"rank_by": "dst_ip"}); !res.IsError || len(f.requests) != 1 {
			t.Errorf("devices %s: ran a query: %v", devices, f.requests)
		}
	}
}

// TestInactiveDevices checks that the error names the status, as otherwise it
// is not apparent why a site has no devices.
func TestInactiveDevices(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{devicesURL: strings.ReplaceAll(devicesJSON, `"V"`, `"OTHER"`)}}
	res := f.call(t, "kentik_query_toptalkers", map[string]any{"rank_by": "dst_ip", "site_name": "fra"})
	if got := text(t, res); !res.IsError || !strings.Contains(got, "OTHER") {
		t.Errorf("unexpected result: %s", got)
	}
}

func TestIncompleteWarnings(t *testing.T) {
	devices := strings.TrimSuffix(devicesJSON, "}") + `,"invalidCount":2}`
	f := &fakeKentik{responses: map[string]string{
		devicesURL: devices, interfacesURL: `{"interfaces":[],"invalidCount":3}`, topXURL: `{"results":[{"data":[]}]}`,
	}}
	for tool, args := range map[string]map[string]any{
		"kentik_search_devices":      nil,
		"kentik_list_all_interfaces": nil,
		"kentik_query_toptalkers":    {"rank_by": "dst_ip", "site_name": "ams"},
		"kentik_compare_sites":       {"sites": "AMS", "dimension": "AS_dst"},
	} {
		if got := text(t, f.call(t, tool, args)); !strings.Contains(got, "could not return 2 devices") {
			t.Errorf("%s: no warning:\n%s", tool, got)
		}
	}
	if got := text(t, f.call(t, "kentik_list_all_interfaces", nil)); !strings.Contains(got, "could not return 3 interfaces") {
		t.Errorf("no warning about interfaces:\n%s", got)
	}

	f.responses[interfacesURL+"?filters.deviceIds=1"] = `{"interfaces":[{"id":"9"}],"invalidCount":3}`
	if got := text(t, f.call(t, "kentik_list_interfaces", map[string]any{"device_id": "1"})); !strings.Contains(got, "could not return 3 interfaces") {
		t.Errorf("no warning about a device's interfaces:\n%s", got)
	}
	f.responses[labelsURL] = `{"labels":[],"invalidCount":4}`
	if got := text(t, f.call(t, "kentik_get_label", map[string]any{"label_id": "1"})); !strings.Contains(got, "could not return 4 labels") {
		t.Errorf("no warning about labels:\n%s", got)
	}
}

func TestListAlertsRequest(t *testing.T) {
	tests := []struct {
		name     string
		args     map[string]any
		lookback time.Duration
		filters  map[string]string // besides activeAt
	}{
		{"default", nil, time.Hour, nil},
		{"lookback", map[string]any{"lookback_minutes": 1.5}, 90 * time.Second, nil},
		{"active", map[string]any{"status": "alarm"}, time.Hour, map[string]string{"states": `["ALERT_STATE_ACTIVE"]`}},
		{"needs ack", map[string]any{"status": "ACKREQ"}, time.Hour, map[string]string{"ackStates": `["ALERT_ACKNOWLEDGEMENT_REQUIRED"]`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeKentik{responses: map[string]string{alertsURL: `{}`}}
			before := time.Now().Truncate(time.Second)
			f.call(t, "kentik_list_alerts", tt.args)
			after := time.Now()
			if len(f.bodies) != 1 {
				t.Fatalf("got %d requests, want 1", len(f.bodies))
			}

			var body struct {
				Pagination, Sorting json.RawMessage
				Filters             map[string]json.RawMessage
			}
			if err := json.Unmarshal([]byte(f.bodies[0]), &body); err != nil {
				t.Fatal(err)
			}
			if got, want := string(body.Pagination), `{"limit":100,"offset":0}`; got != want {
				t.Errorf("pagination %s, want %s", got, want)
			}
			if got, want := string(body.Sorting), `{"fields":[{"by":"BY_START_TIME","order":"ORDER_DESCENDING"}]}`; got != want {
				t.Errorf("sorting %s, want %s", got, want)
			}

			var active struct{ Start, End time.Time }
			if err := json.Unmarshal(body.Filters["activeAt"], &active); err != nil {
				t.Fatal(err)
			}
			if active.End.Before(before) || active.End.After(after) {
				t.Errorf("window ends at %v, want now", active.End)
			}
			// The times are truncated to seconds.
			if d := active.End.Sub(active.Start) - tt.lookback; d.Abs() > time.Second {
				t.Errorf("window is %v, want %v", active.End.Sub(active.Start), tt.lookback)
			}

			delete(body.Filters, "activeAt")
			got := make(map[string]string)
			for k, v := range body.Filters {
				got[k] = string(v)
			}
			if !maps.Equal(got, tt.filters) {
				t.Errorf("filters %v, want %v", got, tt.filters)
			}
		})
	}
}

func TestListAlerts(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{
		alertsURL: `{"pagination":{"hasMoreResults":false},"alerts":[
			{"id":"a","source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},"state":"ALERT_STATE_ACTIVE","severity":"SEVERITY_MAJOR",
			 "acknowledgement":{"state":"ALERT_ACKNOWLEDGEMENT_REQUIRED"},"startTimeAt":"2026-01-02T03:04:05Z",
			 "flow":{"alertKeyDetails":{
				"InterfaceID_src":{"device":{"name":"edge1"},"interface":{"description":"uplink"}},
				"IP_dst":{"extendedValue":"192.0.2.9"},"Port_dst":{}}}},
			{"id":"b","source":{"policyType":"POLICY_TYPE_DEVICE","id":"43"},"state":"ALERT_STATE_CLEAR","severity":"SEVERITY_MINOR",
			 "nms":{"groupKey":{"device_id":"1","ifindex":"7"}}},
			{"id":"odd","state":7}]}`,
		policiesURL: `{"policies":[{"source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},"name":"UDP | flood"}]}`,
	}}
	got := text(t, f.call(t, "kentik_list_alerts", map[string]any{"status": "ackReq"}))
	for _, want := range []string{
		`| UDP \| flood (protect 42) | active (ackReq) | major | 2026-01-02T03:04:05Z | IP_dst=192.0.2.9, InterfaceID_src=edge1 / uplink, Port_dst | a |`,
		"| device 43 | clear | minor |  | device_id=1, ifindex=7 | b |",
		"| unrecognized alert, see raw JSON |",
		`"id": "odd"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	if strings.Contains(got, `"id": "a"`) {
		t.Error("raw JSON included without being asked for")
	}
	if want := `"ackStates":["ALERT_ACKNOWLEDGEMENT_REQUIRED"]`; !strings.Contains(f.bodies[0], want) {
		t.Errorf("missing %s in request: %s", want, f.bodies[0])
	}
	if want := `"sources":[{"policyType":"POLICY_TYPE_PROTECT","id":"42"},{"policyType":"POLICY_TYPE_DEVICE","id":"43"}]`; !strings.Contains(f.bodies[1], want) {
		t.Errorf("missing %s in request: %s", want, f.bodies[1])
	}

	if got := text(t, f.call(t, "kentik_list_alerts", map[string]any{"include_raw": true})); !strings.Contains(got, `"id": "a"`) || strings.Count(got, `"id": "odd"`) != 1 {
		t.Errorf("raw JSON is not each alert once:\n%s", got)
	}

	delete(f.responses, policiesURL)
	if got := text(t, f.call(t, "kentik_list_alerts", nil)); !strings.Contains(got, "Policy names are unavailable") || !strings.Contains(got, "| protect 42 |") {
		t.Errorf("no fallback without policy names:\n%s", got)
	}

	for _, args := range []map[string]any{{"status": "bogus"}, {"limit": 0}, {"limit": 1001}} {
		if res := f.call(t, "kentik_list_alerts", args); !res.IsError {
			t.Errorf("no error for %v", args)
		}
	}
}

// alertPages serves a list of alerts, a page at a time.
type alertPages struct {
	ids        []string
	pageSize   int
	pagination func(end, total int) string
	afterPage  func(p *alertPages)
	failFrom   int // page to start failing at, if not 0
	requests   int
}

func (p *alertPages) RoundTrip(r *http.Request) (*http.Response, error) {
	var req struct {
		Pagination struct{ Offset int }
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		return nil, err
	}
	p.requests++
	status, body := http.StatusOK, "{}"
	if p.failFrom != 0 && p.requests >= p.failFrom {
		status = http.StatusTooManyRequests
	} else {
		start := min(req.Pagination.Offset, len(p.ids))
		end := min(start+p.pageSize, len(p.ids))
		var alerts []string
		for _, id := range p.ids[start:end] {
			alerts = append(alerts, fmt.Sprintf(`{"id":%q,"flow":{"alertKeyDetails":{"key-%s-":{}}}}`, id, id))
		}
		body = fmt.Sprintf(`{"pagination":%s,"alerts":[%s]}`, p.pagination(end, len(p.ids)), strings.Join(alerts, ","))
		if p.afterPage != nil {
			p.afterPage(p)
		}
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
}

func TestListAlertsPaging(t *testing.T) {
	none := func(end, total int) string { return `{}` }
	hasMore := func(end, total int) string { return fmt.Sprintf(`{"hasMoreResults":%t}`, end < total) }
	total := func(end, total int) string { return fmt.Sprintf(`{"totalCount":"%d"}`, total) }
	tests := []struct {
		name                string
		alerts              int
		pageSize            int
		limit               int
		pagination          func(end, total int) string
		failFrom            int
		dropAfterFirst      bool
		want                int
		wantMore, wantError bool
	}{
		{name: "has more", alerts: 250, pageSize: 100, limit: 1000, pagination: hasMore, want: 250},
		{name: "total count", alerts: 250, pageSize: 100, limit: 1000, pagination: total, want: 250},
		{name: "no pagination info", alerts: 250, pageSize: 100, limit: 1000, pagination: none, want: 250},
		{name: "exact pages without info", alerts: 100, pageSize: 100, limit: 1000, pagination: none, want: 100},
		{name: "short pages", alerts: 120, pageSize: 50, limit: 1000, pagination: hasMore, want: 120},
		{name: "exactly the limit", alerts: 100, pageSize: 100, limit: 100, pagination: hasMore, want: 100},
		{name: "over the limit", alerts: 101, pageSize: 100, limit: 100, pagination: hasMore, want: 100, wantMore: true},
		{name: "default limit", alerts: 150, pageSize: 100, pagination: hasMore, want: 100, wantMore: true},
		{name: "small limit", alerts: 50, pageSize: 100, limit: 5, pagination: hasMore, want: 5, wantMore: true},
		{name: "maximum", alerts: 1000, pageSize: 100, limit: 1000, pagination: hasMore, want: 1000},
		{name: "too many short pages", alerts: 1000, pageSize: 20, limit: 1000, pagination: hasMore, want: 130, wantMore: true},
		{name: "later page fails", alerts: 250, pageSize: 100, limit: 1000, pagination: hasMore, failFrom: 2, want: 100, wantError: true},
		{name: "alerts clear while paging", alerts: 250, pageSize: 100, limit: 1000, pagination: hasMore, dropAfterFirst: true, want: 250},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { // to not wait for retries
				p := &alertPages{pageSize: tt.pageSize, pagination: tt.pagination, failFrom: tt.failFrom}
				for i := range tt.alerts {
					p.ids = append(p.ids, fmt.Sprint(i))
				}
				if tt.dropAfterFirst {
					p.afterPage = func(p *alertPages) {
						if p.requests == 1 {
							p.ids = p.ids[5:]
						}
					}
				}
				c := connectWith(t, kentik.Config{HTTPClient: &http.Client{Transport: p}})
				var req mcp.CallToolRequest
				req.Params.Name = "kentik_list_alerts"
				if tt.limit != 0 {
					req.Params.Arguments = map[string]any{"limit": tt.limit}
				}
				res, err := c.CallTool(t.Context(), req)
				if err != nil {
					t.Fatal(err)
				}
				got := text(t, res)
				if !strings.Contains(got, fmt.Sprintf("## Alerts (%d)", tt.want)) {
					t.Errorf("want %d alerts, got:\n%.200s", tt.want, got)
				}
				for i := range tt.want {
					if n := strings.Count(got, fmt.Sprintf("key-%d-", i)); n != 1 {
						t.Errorf("alert %d shown %d times", i, n)
					}
				}
				if more := strings.Contains(got, "There are more alerts"); more != tt.wantMore {
					t.Errorf("more alerts reported: %t, want %t", more, tt.wantMore)
				}
				if failed := strings.Contains(got, "some alerts are missing"); failed != tt.wantError {
					t.Errorf("missing alerts reported: %t, want %t", failed, tt.wantError)
				}
			})
		})
	}
}

func TestEURegion(t *testing.T) {
	f := &fakeKentik{}
	client := kentik.NewClient(kentik.Config{Region: "eu", HTTPClient: &http.Client{Transport: f}})
	_, _ = client.V6(t.Context(), "GET", "/x", nil)
	_, _ = client.Query(t.Context(), "/y", nil)
	for i, want := range []string{"grpc.api.kentik.eu", "api.kentik.eu"} {
		u, err := url.Parse(strings.Fields(f.requests[i])[1])
		if err != nil || u.Host != want {
			t.Errorf("request %d went to %v, want %s", i, u, want)
		}
	}
}
