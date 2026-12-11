package tools_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	grpcHost = "https://grpc.api.kentik.com"

	devicesURL    = "GET " + grpcHost + "/device/v202504beta2/device"
	interfacesURL = "GET " + grpcHost + "/interface/v202108alpha1/interfaces"
	labelsURL     = "GET " + grpcHost + "/label/v202210/labels"
	alertsURL     = "POST " + grpcHost + "/v202505/alerts"
	topXURL       = "POST https://api.kentik.com/api/v5/query/topXdata"
	queryURL      = "POST https://api.kentik.com/api/v5/query/url"

	devicesJSON = `{"devices":[
		{"id":"1","deviceName":"edge1","deviceSubtype":"router","deviceStatus":"V","deviceSnmpIp":"192.0.2.1","site":{"siteName":"AMS"},"labels":[{"name":"border"}]},
		{"id":"2","deviceName":"core1","deviceSubtype":"router","deviceStatus":"V","site":{"siteName":"FRA"},"labels":[]},
		{"id":"3","deviceName":"old1","deviceSubtype":"router","deviceStatus":"D","site":{"siteName":"AMS"},"labels":[{"name":"border"}]}]}`
)

// fakeKentik answers requests by "METHOD URL" and records them.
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
	if len(res.Content) != 1 {
		t.Fatalf("got %d content items, want 1", len(res.Content))
	}
	tc, ok := res.Content[0].(mcp.TextContent)
	if !ok {
		t.Fatalf("unexpected content %T", res.Content[0])
	}
	return tc.Text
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
		{"kentik_list_interfaces", map[string]any{"device_id": "1"}, []string{interfacesURL + "?filters.deviceIds=1"}},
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
		{"kentik_list_alerts", nil, []string{alertsURL}},

		// Flow queries have no V6 API.
		{"kentik_query_data", query, []string{topXURL}},
		{"kentik_query_compare", query, []string{topXURL, topXURL}},
		{"kentik_query_url", query, []string{queryURL}},
		{"kentik_query_toptalkers", map[string]any{"rank_by": "dst_asn", "device_label": "border"}, []string{devicesURL, topXURL}},
		{"kentik_compare_sites", map[string]any{"sites": "AMS", "dimension": "AS_dst"}, []string{devicesURL, topXURL}},
		{"kentik_capacity_plan", nil, []string{topXURL}},
		{"kentik_get_interface_counters", map[string]any{"direction": "in"}, []string{topXURL}},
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
			f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, topXURL: `{}`}}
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

func TestListAlerts(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{alertsURL: `{"pagination":{"hasMoreResults":false},"alerts":[
		{"id":"a","source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},"state":"ALERT_STATE_ACTIVE","severity":"SEVERITY_MAJOR",
		 "acknowledgement":{"state":"ALERT_ACKNOWLEDGEMENT_REQUIRED"},"startTimeAt":"2026-01-02T03:04:05Z",
		 "flow":{"alertKeyDetails":{"IP_dst":{"extendedValue":"192.0.2.9"}}}},
		{"id":"b","source":{"policyType":"POLICY_TYPE_NMS","id":"43"},"state":"ALERT_STATE_CLEAR","severity":"SEVERITY_MINOR",
		 "nms":{"groupKey":{"device_id":"1","ifindex":"7"}}}]}`}}
	got := text(t, f.call(t, "kentik_list_alerts", map[string]any{"status": "ackReq"}))
	for _, want := range []string{
		"| protect 42 | active (ackReq) | major | 2026-01-02T03:04:05Z | IP_dst=192.0.2.9 |",
		"| nms 43 | clear | minor |  | device_id=1, ifindex=7 |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}

	if want := `"ackStates":["ALERT_ACKNOWLEDGEMENT_REQUIRED"]`; !strings.Contains(f.bodies[0], want) {
		t.Errorf("missing %s in request: %s", want, f.bodies[0])
	}
	if res := f.call(t, "kentik_list_alerts", map[string]any{"status": "bogus"}); !res.IsError {
		t.Error("no error for unknown status")
	}
}

// TestListAlertsPaging checks that full pages are followed up to a limit.
func TestListAlertsPaging(t *testing.T) {
	page := `{"alerts":[{}` + strings.Repeat(",{}", 99) + `]}`
	f := &fakeKentik{responses: map[string]string{alertsURL: page}}
	got := text(t, f.call(t, "kentik_list_alerts", nil))
	if len(f.requests) != 10 || !strings.Contains(f.bodies[9], `"offset":900`) {
		t.Errorf("got %d requests, want 10", len(f.requests))
	}
	if !strings.Contains(got, "Only the 1000 most recent alerts are shown") {
		t.Error("truncation not reported")
	}
}

func TestEURegion(t *testing.T) {
	f := &fakeKentik{}
	client := kentik.NewClient(kentik.Config{Region: "eu", HTTPClient: &http.Client{Transport: f}})
	_, _ = client.V6("GET", "/x", nil)
	_, _ = client.Query("/y", nil)
	for i, want := range []string{"grpc.api.kentik.eu", "api.kentik.eu"} {
		u, err := url.Parse(strings.Fields(f.requests[i])[1])
		if err != nil || u.Host != want {
			t.Errorf("request %d went to %v, want %s", i, u, want)
		}
	}
}
