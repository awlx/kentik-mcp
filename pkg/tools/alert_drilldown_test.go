package tools_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const alertURL = "GET " + grpcHost + "/v202505/alerts/x1"

// alertServer answers requests for the alert "x1" and its policy.
func alertServer(alert, policy string) *flowServer {
	s := &flowServer{
		fakeKentik: fakeKentik{responses: map[string]string{alertURL: `{"alert":` + alert + `}`}},
		rows: func(q map[string]any) []map[string]any {
			at, _ := time.Parse("2006-01-02 15:04:05", q["starting_time"].(string))
			current := at.After(time.Date(2025, 3, 5, 0, 0, 0, 0, time.UTC))
			row := func(key string, pps float64) map[string]any {
				return map[string]any{"key": key, "avg_pkts_per_sec": pps, "avg_bits_per_sec": pps}
			}
			if dimension(q) == "Traffic" {
				r := row("Total", 5e5)
				r["timeSeries"] = map[string]any{"both_pkts_per_sec": map[string]any{"flow": []any{[]any{at.UnixMilli(), 1e6, 60}}}}
				return []map[string]any{r}
			}
			if current {
				return []map[string]any{row("a|b", 3e6), row("c", 1e6)}
			}
			return []map[string]any{row("a|b", 1e6)}
		},
	}
	if policy != "" {
		s.responses[policiesURL] = `{"policies":[` + policy + `]}`
	}
	return s
}

func flowAlert(keys string) string {
	return `{"id":"x1","source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},
		"state":"ALERT_STATE_CLEAR","severity":"SEVERITY_MAJOR","highestSeverity":"SEVERITY_CRITICAL",
		"eventStartTimeAt":"2025-03-08T11:40:41.903248Z","startTimeAt":"2025-03-08T12:00:41.902774Z","endTimeAt":"2025-03-08T12:20:42.2Z",
		"flow":{"metricValues":[{"name":"packets","value":1500000},{"name":"bits","value":18e9},{"name":"unique_src_ip","value":38},{"name":"odd","value":"NaN"}],
			"activationStatus":"ACTIVATION_STATUS_BASELINE_USED_FOUND","baselineValue":700000,
			"alertKeyDetails":{` + keys + `}},"mitigationId":"0"}`
}

const floodPolicy = `{"source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},"name":"Flood","flow":{"dataset":{
	"sources":{"allDevices":true},"filters":{},"dimensions":["IP_dst"]}}}`

func TestInvestigateAlert(t *testing.T) {
	s := alertServer(flowAlert(`"IP_dst":{"extendedValue":"192.0.2.9"}`), floodPolicy)
	got := text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": " x1 "}))
	checkContains(t, got,
		"# Alert x1", "Policy: Flood (protect 42)", "State: clear", "Severity: major, at worst critical",
		"First trigger: 2025-03-08 11:40:41 UTC", "Ended: 2025-03-08 12:20:42 UTC",
		"packets 1.50M, bits 18.00 Gbps, unique_src_ip 38, odd NaN",
		"Baseline of the policy: baseline used found, value 700.00K",
		"| IP_dst | 192.0.2.9 | yes |",
		"- Filter: inet_dst_addr ILIKE 192.0.2.9\n", "- Metric: packets (from",
		"| 1 | Total | 500.00K | 1.00M | 2025-03-08 11:10:00 |",
		"Current: 2025-03-08 11:40:00 to 2025-03-08 12:21:00 UTC",
		"Baseline: 2025-03-01 11:40:00 to 2025-03-01 12:21:00 UTC",
		"#### By AS_src", "#### By Port_dst",
		"Total: 4.00M, baseline 1.00M, change +3.00M (+300.0%)",
		`| a\|b | 1.00M | 3.00M | +2.00M | +200.0% |  |`,
		"| c | 0.00 | 1.00M | +1.00M | n/a | new |",
		"This took 5 flow queries")
	checkAbsent(t, got, "more traffic than the alert", "some devices", "failed", "Warning")

	if want := []string{alertURL, policiesURL, devicesURL}; !slices.Equal(s.requests, want) {
		t.Errorf("requests %v, want %v", s.requests, want)
	}
	checkContains(t, s.bodies[1], `"sources":[{"policyType":"POLICY_TYPE_PROTECT","id":"42"}]`)
	var windows []string
	for _, q := range s.queries {
		windows = append(windows, fmt.Sprint(dimension(q), q["starting_time"], q["ending_time"]))
		checkContains(t, fmt.Sprint(q["filters_obj"]), "filterField:inet_dst_addr filterValue:192.0.2.9 operator:ILIKE")
		if q["metric"] != "packets" || q["device_name"] != "edge1,core1" || q["lookback_seconds"] != 0.0 {
			t.Errorf("wrong query %v", q)
		}
	}
	if want := []string{
		"Traffic2025-03-08 11:10:002025-03-08 12:51:00",
		"AS_src2025-03-08 11:40:002025-03-08 12:21:00", "AS_src2025-03-01 11:40:002025-03-01 12:21:00",
		"Port_dst2025-03-08 11:40:002025-03-08 12:21:00", "Port_dst2025-03-01 11:40:002025-03-01 12:21:00",
	}; !slices.Equal(windows, want) {
		t.Errorf("queries:\n got %q\nwant %q", windows, want)
	}

	s = alertServer(flowAlert(`"IP_dst":{"extendedValue":"192.0.2.9"}`), floodPolicy)
	got = text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1", "dimensions": "Proto, Proto", "lead_in_minutes": 60, "offset_seconds": 86400}))
	checkContains(t, got, "#### By Proto", "Baseline: 2025-03-07 11:40:00", "From 2025-03-08 10:40:00 to 2025-03-08 13:21:00", "took 3 flow")
}

func TestInvestigateAlertFilters(t *testing.T) {
	const device = `"device":{"id":"1","name":"edge1"}`
	for _, tt := range []struct {
		keys     string
		filters  string // as shown, or empty if there must be no queries
		unmapped string
	}{
		{`"IP_src":{"extendedValue":"2001:db8::1"},"IP_dst":{"extendedValue":"192.0.2.9"}`, "inet_dst_addr ILIKE 192.0.2.9 and inet_src_addr ILIKE 2001:db8::1", ""},
		{`"IP_dst_cidr_24_48":{"extendedValue":"192.0.2.0/24"}`, "inet_dst_addr ILIKE 192.0.2.0/24", ""},
		{`"AS_src":{"extendedValue":"64500"},"AS_dst":{"extendedValue":"Example (2),DE (64501)"}`, "dst_as = 64501 and src_as = 64500", ""},
		{`"Port_src":{"extendedValue":"53"},"Port_dst":{"extendedValue":"443"},"Proto":{"extendedValue":"UDP (17)"}`, "l4_dst_port = 443 and l4_src_port = 53 and protocol = 17", ""},
		{`"Geography_src":{"extendedValue":"DE"},"Geography_dst":{"extendedValue":"Norway (NO)"}`, "dst_geo = NO and src_geo = DE", ""},
		{`"i_device_site_name":{"site":{"name":"AMS"}},"i_src_connect_type_name":{"extendedValue":"transit"}`, "i_device_site_name = AMS and i_src_connect_type_name = transit", ""},
		{`"i_device_id":{` + device + `}`, "i_device_id = 1", ""},
		{`"InterfaceID_src":{` + device + `,"interface":{"snmpId":"7","description":"uplink"}}`, "input_port = 7 and i_device_id = 1", ""},
		{`"InterfaceID_dst":{"interface":{"snmpId":"7"}},"i_device_id":{"extendedValue":"1"}`, "output_port = 7 and i_device_id = 1", ""},

		// SNMP IDs alone are ambiguous.
		{`"InterfaceID_dst":{"interface":{"snmpId":"7"}}`, "", "InterfaceID_dst"},
		{`"IP_dst":{"extendedValue":"192.0.2.9"},"custom":{"extendedValue":"x"}`, "inet_dst_addr ILIKE 192.0.2.9", "custom"},
		{`"IP_dst":{"extendedValue":"%"}`, "", "IP_dst"},
		{`"IP_dst":{}`, "", "IP_dst"},
		{`"IP_dst_cidr_0":{"extendedValue":"0.0.0.0/0"}`, "", "IP_dst_cidr_0"},
		{`"AS_src":{"extendedValue":"---"},"Geography_src":{"extendedValue":"Norway"}`, "", "AS_src"},
	} {
		s := alertServer(flowAlert(tt.keys), strings.Replace(floodPolicy, `"dimensions":["IP_dst"]`, `"dimensions":[]`, 1))
		res := s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})
		got := text(t, res)
		if tt.unmapped != "" {
			checkContains(t, got, fmt.Sprintf("| %s | ", tt.unmapped), " | no |")
		}
		if tt.filters == "" {
			checkContains(t, got, "The traffic was not queried: none of the dimensions")
			if len(s.queries) != 0 || slices.Contains(s.requests, devicesURL) {
				t.Errorf("%s: queried unrelated traffic", tt.keys)
			}
			continue
		}
		checkContains(t, got, "- Filter: "+tt.filters+"\n")
		if included := strings.Contains(got, "includes more traffic than the alert is about, as it is not filtered by: "+tt.unmapped+"**"); included != (tt.unmapped != "") {
			t.Errorf("%s: says it includes more traffic: %t:\n%s", tt.keys, included, got)
		}
		n := strings.Count(tt.filters, " and ") + 1
		for _, q := range s.queries {
			if got := strings.Count(fmt.Sprint(q["filters_obj"]), "filterField"); got != n {
				t.Errorf("%s: %d filters in query, want %d", tt.keys, got, n)
			}
		}
	}
}

func TestInvestigateAlertPolicy(t *testing.T) {
	call := func(keys, policy string) (string, *flowServer) {
		s := alertServer(flowAlert(keys), policy)
		return text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})), s
	}
	const ip = `"IP_dst":{"extendedValue":"192.0.2.9"}`

	// What limits the alert beyond its dimensions is pointed out.
	got, _ := call(ip, `{"source":{"policyType":"POLICY_TYPE_PROTECT","id":"42"},"name":"Flood","flow":{"dataset":{
		"sources":{"deviceIds":["1"]},"dimensions":["IP_dst","Port_src"],
		"filters":{"connector":"FILTER_CONNECTOR_AND","filters":[{"field":"protocol","operator":"OPERATOR_EQUALS","value":"6"}],
			"groups":[{"not":true,"connector":"FILTER_CONNECTOR_OR","filters":[{"field":"src_as","operator":"OPERATOR_NOT_EQUALS","value":"64500"},{"field":"x","operator":"OPERATOR_EXISTS"}]}],
			"saved":[{"id":"9"}]}}}}`)
	checkContains(t, got, "not filtered by: Port_src**", "| Port_src | unknown | no |", "The policy only looks at some devices",
		"than the alert is about:** protocol equals 6 and (not (src_as not equals 64500 or x exists)) and saved filter 9")

	got, _ = call(ip, "")
	checkContains(t, got, "protect 42 (its details are unavailable", "The policy is not available", "took 5 flow queries")
	got, _ = call(ip, `{"source":{"policyType":"POLICY_TYPE_TRAFFIC","id":"42"},"name":"Other"}`)
	checkContains(t, got, "Kentik has no details", "The policy is not available")
	checkAbsent(t, got, "Other")

	// All traffic is only queried if that is what the alert is about.
	total := strings.Replace(floodPolicy, "IP_dst", "Traffic", 1)
	got, s := call("", total)
	checkContains(t, got, "none, as the alert is about all traffic", "took 5 flow queries")
	if s.queries[0]["filters_obj"] != nil {
		t.Errorf("unexpected filter: %v", s.queries[0])
	}
	// That is not so if the policy limits it, or may do so.
	for _, tt := range [][2]string{
		{strings.Replace(total, `"filters":{}`, `"filters":{"filters":[{"field":"protocol","operator":"OPERATOR_EQUALS","value":"6"}]}`, 1), "the filters of its policy, which can't be applied: protocol equals 6"},
		{strings.Replace(total, `"allDevices":true`, `"siteIds":["1"]`, 1), "of the devices of its policy"},
		{strings.Replace(total, `"allDevices":true`, ``, 1), "of the devices of its policy"},
		{"", "the policy is not available"},
	} {
		got, s := call(`"Traffic":{"extendedValue":"Total"}`, tt[0])
		checkContains(t, got, "The traffic was not queried", tt[1])
		checkAbsent(t, got, "about all traffic\n")
		if len(s.queries) != 0 {
			t.Errorf("%s: queried all traffic", tt[1])
		}
	}
	got, s = call("", "")
	checkContains(t, got, "Kentik does not say which traffic")
	if len(s.queries) != 0 {
		t.Error("queried all traffic")
	}
}

func TestInvestigateNonFlowAlert(t *testing.T) {
	for _, tt := range []struct {
		alert string
		want  []string
	}{
		{`{"id":"x1","source":{"policyType":"POLICY_TYPE_INTERFACE","id":"42"},"state":"ALERT_STATE_ACTIVE","acknowledgement":{"state":"ALERT_ACKNOWLEDGEMENT_REQUIRED"},
			"nms":{"groupKey":{"device_id":"1","ifindex":"7"},"metricValues":{"if":{"metrics":{"util":97.5}}},"previousMetricValues":{"if":{"metrics":{"util":"NaN"}}}}}`,
			[]string{"interface 42", "active (needs acknowledgement)", "device_id=1, ifindex=7", "Values: if util = 97.5", "Previous values: if util = NaN", "kentik_get_interface_counters"}},
		{`{"id":"x1","source":{"policyType":"POLICY_TYPE_KMETRICS","id":"42"},"flow":{"alertKeyDetails":{"k":{}}}}`, nil},
		{`{"id":"x1","source":{}}`, []string{"State: unknown", "kentik_list_synthetic_tests"}},
		{`{"id":"x1"}`, []string{"kentik_list_bgp_monitors"}},
	} {
		s := alertServer(tt.alert, "")
		res := s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})
		checkContains(t, text(t, res), append(tt.want, "not about flows")...)
		if res.IsError || len(s.queries) != 0 || slices.Contains(s.requests, devicesURL) {
			t.Errorf("%s: error %t, requests %v", tt.alert, res.IsError, s.requests)
		}
	}

	// The policy of a flow alert may be gone.
	s := alertServer(strings.Replace(flowAlert(`"IP_dst":{"extendedValue":"192.0.2.9"}`), "TYPE_PROTECT", "TYPE_INVALID_MAPPING", 1), "")
	s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})
	if len(s.queries) != 5 || slices.Contains(s.requests, policiesURL) {
		t.Errorf("%d queries, requests %v", len(s.queries), s.requests)
	}
}

func TestInvestigateAlertTimes(t *testing.T) {
	// The time is 2000-01-01 00:00 UTC.
	for _, tt := range []struct {
		name, state, start, end string
		want                    []string
		queries                 int
	}{
		{"active", "ACTIVE", "1999-12-31T23:00:30Z", "", []string{"From 1999-12-31 22:30:00 to 1999-12-31 23:55:00", "Current: 1999-12-31 23:00:00 to 1999-12-31 23:55:00"}, 5},
		{"stale end", "ACTIVE", "1999-12-31T23:00:30Z", "1999-12-31T23:10:00Z", []string{"to 1999-12-31 23:55:00"}, 5},
		{"too new to compare", "ACTIVE", "1999-12-31T23:56:00Z", "", []string{"From 1999-12-31 23:26:00 to 1999-12-31 23:55:00", "too new to compare"}, 1},
		{"future", "ACTIVE", "2000-01-02T00:00:00Z", "", []string{"not queried: the alert is too new"}, 0},
		{"long", "ACTIVE", "1999-12-01T10:00:00Z", "", []string{"Current: 1999-12-30 23:55:00 to 1999-12-31 23:55:00", "longer than a day (from 1999-12-01 10:00:00)", "from 1999-12-30 23:55:00 to 1999-12-31 23:55:00 UTC", "the baseline is not normal"}, 5},
		{"long, cleared", "CLEAR", "1999-12-01T10:00:00Z", "1999-12-05T10:00:00Z", []string{"Current: 1999-12-01 10:00:00 to 1999-12-02 10:00:00", "longer than a day"}, 5},
		{"short", "CLEAR", "1999-12-31T12:00:00Z", "1999-12-31T12:01:00Z", []string{"Current: 1999-12-31 12:00:00 to 1999-12-31 12:05:00"}, 5},
		{"no end", "CLEAR", "1999-12-31T12:00:00Z", "", []string{"assumes an hour", "to 1999-12-31 13:00:00"}, 5},
		{"epoch as end", "CLEAR", "1999-12-31T12:00:00Z", "0001-01-01T00:00:00Z", []string{"assumes an hour"}, 5},
		{"no start", "CLEAR", "", "1999-12-31T12:01:00Z", []string{"not queried: the alert has no start time"}, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				alert := fmt.Sprintf(`{"id":"x1","source":{"policyType":"POLICY_TYPE_TRAFFIC","id":"42"},"state":"ALERT_STATE_%s","startTimeAt":%q,"endTimeAt":%q,
					"flow":{"alertKeyDetails":{"AS_dst":{"extendedValue":"64500"}}}}`, tt.state, tt.start, tt.end)
				s := alertServer(alert, "")
				got := text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"}))
				checkContains(t, got, tt.want...)
				if len(s.queries) != tt.queries {
					t.Errorf("%d queries, want %d:\n%s", len(s.queries), tt.queries, got)
				}
				if tt.queries > 0 {
					checkContains(t, got, "bytes (as the metric of the alert is unknown")
				}
			})
		})
	}
}

func TestInvestigateAlertIncomplete(t *testing.T) {
	const ip = `"IP_dst":{"extendedValue":"192.0.2.9"}`
	args := map[string]any{"alert_id": "x1"}

	s := alertServer(flowAlert(ip), floodPolicy)
	s.rows = func(map[string]any) []map[string]any { return nil }
	got := text(t, s.callFlow(t, "kentik_investigate_alert", args))
	checkContains(t, got, "No traffic matches the query", "No traffic in either window")

	s = alertServer(flowAlert(ip), floodPolicy)
	rows := s.rows
	s.rows = func(q map[string]any) []map[string]any {
		if strings.HasPrefix(q["starting_time"].(string), "2025-03-01") {
			return nil
		}
		return rows(q)
	}
	checkContains(t, text(t, s.callFlow(t, "kentik_investigate_alert", args)), "may not be a real change")

	// The total is unknown with more keys than Kentik returns.
	s = alertServer(flowAlert(ip), floodPolicy)
	s.rows = func(q map[string]any) []map[string]any {
		var all []map[string]any
		for i := range 250 {
			all = append(all, map[string]any{"key": fmt.Sprint(i, q["starting_time"]), "avg_pkts_per_sec": 1.0})
		}
		return all
	}
	got = text(t, s.callFlow(t, "kentik_investigate_alert", args))
	checkContains(t, got, "Only the top 250 keys", "490 smaller changes", "Over Time\n\n**This failed: Kentik returned totals, but no time series")
	checkAbsent(t, got, "Total: ")

	// Failures of queries and of listing devices do not hide the alert.
	f := &fakeKentik{responses: map[string]string{alertURL: s.responses[alertURL], devicesURL: devicesJSON, topXURL: `{"error":"overloaded"}`}}
	got = text(t, f.call(t, "kentik_investigate_alert", args))
	checkContains(t, got, "State: clear", "Over Time\n\n**This failed: query failed: unexpected query result", "By AS_src\n\n**This failed: unexpected query result", "overloaded")
	checkAbsent(t, got, "No traffic")
	delete(f.responses, devicesURL)
	checkContains(t, text(t, f.call(t, "kentik_investigate_alert", args)), "State: clear", "not queried: failed to find devices")
	f.responses[devicesURL] = strings.Replace(devicesJSON, "{", `{"invalidCount":3,`, 1)
	checkContains(t, text(t, f.call(t, "kentik_investigate_alert", args)), "could not return 3 devices")
}

func TestInvestigateAlertErrors(t *testing.T) {
	for _, bad := range []map[string]any{
		{}, {"alert_id": ""}, {"alert_id": ".."}, {"alert_id": 7},
		{"alert_id": "x1", "lead_in_minutes": 4}, {"alert_id": "x1", "offset_seconds": 3600},
		{"alert_id": "x1", "dimensions": "a,b,c"}, {"alert_id": "x1", "dimensions": 7}, {"alert_id": "x1", "metric": "fps"},
	} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_investigate_alert", bad); !res.IsError || len(f.requests) != 0 {
			t.Errorf("no error for %v", bad)
		}
	}
	for _, body := range []string{"", "{}", `{"alert":{}}`, `{"alert":null}`, `{"alert":{"id":7}}`, "nope"} {
		f := &fakeKentik{responses: map[string]string{alertURL: body}}
		if res := f.call(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"}); !res.IsError || len(f.requests) != 1 {
			t.Errorf("no error for response %q", body)
		}
	}
	f := &fakeKentik{}
	res := f.call(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})
	if !res.IsError || !strings.Contains(text(t, res), fmt.Sprint("API error ", http.StatusNotFound)) {
		t.Errorf("no error for an unknown alert: %s", text(t, res))
	}
}

// TestInvestigateAlertActivation checks that the window includes when the
// alert activated, even if that was long after its first trigger.
func TestInvestigateAlertActivation(t *testing.T) {
	for end, want := range map[string]string{
		"2025-03-08T11:00:00Z": "Current: 2025-03-07 11:00:00 to 2025-03-08 11:00:00",
		"2025-03-20T12:00:00Z": "Current: 2025-03-08 10:00:00 to 2025-03-09 10:00:00",
		"":                     "Current: 2025-03-07 11:00:00 to 2025-03-08 11:00:00",
	} {
		s := alertServer(fmt.Sprintf(`{"id":"x1","source":{"policyType":"POLICY_TYPE_TRAFFIC","id":"42"},"state":"ALERT_STATE_CLEAR",
			"eventStartTimeAt":"2025-03-05T10:00:00Z","startTimeAt":"2025-03-08T10:00:00Z","endTimeAt":%q,
			"flow":{"alertKeyDetails":{"AS_dst":{"extendedValue":"64500"}}}}`, end), "")
		checkContains(t, text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"})), want, "longer than a day")
	}
}

func TestInvestigateAlertDimensions(t *testing.T) {
	const (
		ips    = `"IP_src":{"extendedValue":"192.0.2.1"},"IP_dst":{"extendedValue":"192.0.2.9"}`
		tuple  = ips + `,"Port_dst":{"extendedValue":"443"},"Proto":{"extendedValue":"6"}`
		iface  = `,"InterfaceID_src":{"device":{"id":"1"},"interface":{"snmpId":"7"}}`
		source = `,"Port_src":{"extendedValue":"53"}`
		geo    = `,"Geography_src":{"extendedValue":"DE"}`
	)
	for keys, want := range map[string][]string{
		ips:                                  {"Port_dst", "InterfaceID_src"},
		tuple:                                {"InterfaceID_src", "Port_src"},
		tuple + iface:                        {"Port_src", "Geography_src"},
		tuple + iface + source:               {"Geography_src"},
		tuple + source + geo:                 {"InterfaceID_src", "i_device_id"},
		tuple + iface + source + geo:         nil,
		`"AS_src":{"extendedValue":"64500"}`: {"AS_dst", "Port_dst"},
	} {
		s := alertServer(flowAlert(keys), floodPolicy)
		got := text(t, s.callFlow(t, "kentik_investigate_alert", map[string]any{"alert_id": "x1"}))
		var dims []string
		for _, q := range s.queries[1:] {
			if d := dimension(q); !slices.Contains(dims, d) {
				dims = append(dims, d)
			}
		}
		if !slices.Equal(dims, want) {
			t.Errorf("%s: compared by %v, want %v", keys, dims, want)
		}
		if want == nil {
			checkContains(t, got, "Nothing was compared")
		}
	}
}

func TestInvestigateAlertMetric(t *testing.T) {
	level := func(severity, conditions string) string {
		return fmt.Sprintf(`{"severity":"SEVERITY_%s","flow":{"conditions":[%s]}}`, severity, conditions)
	}
	static := func(metric string) string { return fmt.Sprintf(`{"static":{"metric":%q,"value":1}}`, metric) }
	const baseline = `{"baseline":{"percentage":"50"}}`
	for _, tt := range []struct {
		name, levels, metrics, arg string
		metric, note               string
	}{
		// The values of the alert start with packets, and its severity is major.
		{"condition", level("MINOR", static("in_bits")) + "," + level("MAJOR", baseline+","+static("bits")), "packets", "", "bytes", "from the condition"},
		{"ratio", level("MAJOR", `{"ratio":{"lhsMetric":"out_bits","rhsMetric":"packets"}}`), "packets", "", "out_bytes", "from the condition"},
		{"highest severity", level("CRITICAL", static("bits")), "packets", "", "bytes", "from the condition"},
		{"no metric in condition", level("MAJOR", baseline), "bits", "", "bytes", "from the metrics of the policy"},
		{"unsupported", level("MAJOR", static("unique_src_ip")), "", "", "packets", "**the alert's metric unique_src_ip cannot be queried"},
		{"override", level("MAJOR", static("bits")), "", "in_packets", "in_packets", "as requested"},
	} {
		policy := strings.Replace(floodPolicy, `"name"`, `"levels":[`+tt.levels+`],"name"`, 1)
		if tt.metrics != "" {
			policy = strings.Replace(policy, `"dimensions"`, fmt.Sprintf(`"metrics":[%q],"dimensions"`, tt.metrics), 1)
		}
		args := map[string]any{"alert_id": "x1"}
		if tt.arg != "" {
			args["metric"] = tt.arg
		}
		s := alertServer(flowAlert(`"IP_dst":{"extendedValue":"192.0.2.9"}`), policy)
		got := text(t, s.callFlow(t, "kentik_investigate_alert", args))
		checkContains(t, got, fmt.Sprintf("- Metric: %s (%s", tt.metric, tt.note))
		for _, q := range s.queries {
			if q["metric"] != tt.metric {
				t.Errorf("%s: queried %v", tt.name, q["metric"])
			}
		}
	}
}
