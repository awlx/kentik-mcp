package tools_test

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tempHome keeps tests from using the contexts of the user.
func tempHome(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	return dir
}

func newFlowServer() *flowServer {
	return &flowServer{rows: func(map[string]any) []map[string]any { return nil }}
}

func saveContext(t *testing.T, args map[string]any) {
	t.Helper()
	if res := newFlowServer().callFlow(t, "kentik_save_context", args); res.IsError {
		t.Fatalf("save context: %s", text(t, res))
	}
}

func TestContext(t *testing.T) {
	tempHome(t)
	saveContext(t, map[string]any{
		"name": " Borders ", "site_name": "ams", "port": 443, "src_as": "64500",
		"filters_json": `{"filterGroups":[{"x":1}]}`,
	})
	tools := map[string]map[string]any{
		"kentik_query_data":             {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_compare":          {"dimension": "AS_dst"},
		"kentik_query_toptalkers":       {"rank_by": "dst_ip"},
		"kentik_query_changes":          {"dimension": "AS_dst"},
		"kentik_query_timeseries":       {},
		"kentik_capacity_plan":          {},
		"kentik_get_interface_counters": {},
		"kentik_compare_sites":          {"sites": "FRA", "dimension": "AS_dst"},
	}
	for tool, base := range tools {
		t.Run(tool, func(t *testing.T) {
			s := newFlowServer()
			args := maps.Clone(base)
			args["context_name"] = "borders"
			res := s.callFlow(t, tool, args)
			got := text(t, res)
			if len(s.queries) == 0 {
				t.Fatalf("no queries: %s", got)
			}
			devices, filtered, note := "edge1", true, ""
			switch tool {
			case "kentik_capacity_plan", "kentik_get_interface_counters":
				filtered, note = false, "filters of context 'Borders' were not applied"
			case "kentik_compare_sites":
				devices, note = "core1", "devices of context 'Borders' were not applied"
			}
			for _, q := range s.queries {
				if q["device_name"] != devices {
					t.Errorf("devices %v, want %s", q["device_name"], devices)
				}
				if filters := fmt.Sprint(q["filters_obj"]); filtered {
					checkContains(t, filters, "filterValue:443", "filterValue:64500", "map[x:1]")
				} else {
					checkContains(t, filters, "<nil>")
				}
			}
			checkContains(t, got, note)
			if note == "" {
				checkAbsent(t, got, "not applied")
			}
		})
	}

	f := &fakeKentik{responses: map[string]string{devicesURL: devicesJSON, queryURL: `{}`}}
	f.call(t, "kentik_query_url", map[string]any{"metric": "bytes", "dimension": "AS_dst", "context_name": "BORDERS"})
	checkContains(t, f.bodies[len(f.bodies)-1], `"device_name":"edge1"`, `"filterValue":"443"`)

	checkContains(t, text(t, newFlowServer().callFlow(t, "kentik_list_contexts", nil)), "src_as: `64500`", "filters_json")
}

// TestContextOverrides checks that arguments win over those of the context.
func TestContextOverrides(t *testing.T) {
	tempHome(t)
	saveContext(t, map[string]any{"name": "c", "site_name": "ams", "port": "443", "dst_as": "64500"})
	for _, tt := range []struct {
		name    string
		args    map[string]any
		devices string
		port    string
	}{
		{"none", nil, "edge1", "443"},
		{"device", map[string]any{"device_name": "core1"}, "core1", "443"},
		{"label", map[string]any{"device_label": "border"}, "edge1", "443"},
		{"port", map[string]any{"port": 80}, "edge1", "80"},
		{"empty", map[string]any{"device_name": " ", "port": ""}, "edge1", "443"},
		{"null", map[string]any{"site_name": nil, "port": nil}, "edge1", "443"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := newFlowServer()
			args := map[string]any{"metric": "bytes", "dimension": "AS_dst", "context_name": "c"}
			maps.Copy(args, tt.args)
			s.callFlow(t, "kentik_query_data", args)
			q := s.queries[0]
			if q["device_name"] != tt.devices {
				t.Errorf("devices %v, want %s", q["device_name"], tt.devices)
			}
			filters := fmt.Sprint(q["filters_obj"])
			checkContains(t, filters, "filterValue:"+tt.port, "filterValue:64500")
			if tt.port != "443" {
				checkAbsent(t, filters, "filterValue:443")
			}
		})
	}
}

// TestContextErrors checks that there is no query without the context, as it
// would be too broad.
func TestContextErrors(t *testing.T) {
	home := tempHome(t)
	check := func(name any, want string) {
		t.Helper()
		s := newFlowServer()
		res := s.callFlow(t, "kentik_query_data", map[string]any{"metric": "bytes", "dimension": "AS_dst", "context_name": name})
		if !res.IsError || len(s.queries) != 0 || !strings.Contains(text(t, res), want) {
			t.Errorf("context %v: %d queries: %s", name, len(s.queries), text(t, res))
		}
	}
	check("typo", "none are saved")
	saveContext(t, map[string]any{"name": "real"})
	check("typo", "real")
	check(7, "not a string")
	if err := os.WriteFile(filepath.Join(home, ".kentik-mcp-contexts.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	check("real", "failed to load")
}

func TestSaveInvalidContext(t *testing.T) {
	tempHome(t)
	for _, bad := range []map[string]any{
		{"name": " "}, {"name": "x", "site_name": 7}, {"name": "x", "filters_json": "{"}, {"name": "x", "port": ","},
		{"name": "x", "site_name": "ams", "device_label": "border"}, {"name": "x", "site_name": "ams", "device_names": "edge1"},
	} {
		if res := newFlowServer().callFlow(t, "kentik_save_context", bad); !res.IsError {
			t.Errorf("saved %v", bad)
		}
	}
}

// TestDirectionalMetrics checks the columns of metrics like in_bytes.
func TestDirectionalMetrics(t *testing.T) {
	for metric, want := range map[string]struct{ rate, value string }{
		"bytes":       {"bits_per_sec", "5.00 Gbps"},
		"in_bytes":    {"in_bits_per_sec", "5.00 Gbps"},
		"out_bytes":   {"out_bits_per_sec", "5.00 Gbps"},
		"packets":     {"pkts_per_sec", "5000.00M"},
		"in_packets":  {"in_pkts_per_sec", "5000.00M"},
		"out_packets": {"out_pkts_per_sec", "5000.00M"},
		"fps":         {"flows_per_sec", "5000.00M"},
	} {
		for tool, args := range map[string]map[string]any{
			"kentik_query_data":    {"dimension": "AS_dst"},
			"kentik_compare_sites": {"dimension": "AS_dst", "sites": "AMS"},
		} {
			s := &flowServer{rows: func(map[string]any) []map[string]any {
				return []map[string]any{{"key": "k", "avg_" + want.rate: 5e9, "p95th_" + want.rate: 6e9, "max_" + want.rate: 7e9}}
			}}
			args["metric"] = metric
			got := text(t, s.callFlow(t, tool, args))
			if s.queries[0]["outsort"] != "avg_"+want.rate {
				t.Errorf("%s %s: sorted by %v", tool, metric, s.queries[0]["outsort"])
			}
			table, _, _ := strings.Cut(got, "<details>")
			checkContains(t, table, want.value, "100.0")
		}
	}
}

// TestOldContexts checks contexts that older versions could save.
func TestOldContexts(t *testing.T) {
	home := tempHome(t)
	contexts := `{"contexts":[{"name":"spaces ","site_name":"ams"},{"name":"several","site_name":"ams","device_label":"border"}]}`
	if err := os.WriteFile(filepath.Join(home, ".kentik-mcp-contexts.json"), []byte(contexts), 0o600); err != nil {
		t.Fatal(err)
	}
	query := func(args map[string]any) (*flowServer, string, bool) {
		s := newFlowServer()
		args["metric"], args["dimension"] = "bytes", "AS_dst"
		res := s.callFlow(t, "kentik_query_data", args)
		return s, text(t, res), res.IsError
	}

	if s, got, isErr := query(map[string]any{"context_name": "spaces "}); isErr || s.queries[0]["device_name"] != "edge1" {
		t.Errorf("context with spaces: %s", got)
	}
	s, got, isErr := query(map[string]any{"context_name": "several"})
	if !isErr || len(s.queries) != 0 {
		t.Errorf("context with several selectors: %s", got)
	}
	checkContains(t, got, "site_name and device_label")
	// They do not matter if overridden.
	if _, got, isErr := query(map[string]any{"context_name": "several", "device_name": "core1"}); isErr {
		t.Errorf("overridden selectors: %s", got)
	}

	if res := newFlowServer().callFlow(t, "kentik_delete_context", map[string]any{"name": "spaces "}); res.IsError {
		t.Errorf("delete: %s", text(t, res))
	}
	checkAbsent(t, text(t, newFlowServer().callFlow(t, "kentik_list_contexts", nil)), "spaces")
}

// TestContextAllFilters checks that every filter of the query tools is saved
// and applied, so that a context never queries more than intended.
func TestContextAllFilters(t *testing.T) {
	tempHome(t)
	saveContext(t, map[string]any{
		"name": "all", "src_ip": "192.0.2.0/24", "dst_ip": "198.51.100.7", "protocol": 17,
		"port": 53, "src_as": "64500", "dst_as": "64501", "src_connect_type": "transit", "dst_connect_type": "ix",
	})
	s := newFlowServer()
	s.callFlow(t, "kentik_query_data", map[string]any{"metric": "bytes", "dimension": "AS_dst", "context_name": "all"})
	if len(s.queries) == 0 {
		t.Fatal("no queries")
	}
	checkContains(t, fmt.Sprint(s.queries[0]["filters_obj"]),
		"inet_src_addr filterValue:192.0.2.0/24", "inet_dst_addr filterValue:198.51.100.7", "protocol filterValue:17",
		"filterValue:53", "filterValue:64500", "filterValue:64501", "filterValue:transit", "filterValue:ix")
	checkContains(t, text(t, newFlowServer().callFlow(t, "kentik_list_contexts", nil)),
		"src_ip: `192.0.2.0/24`", "dst_ip: `198.51.100.7`", "protocol: `17`")
	if res := newFlowServer().callFlow(t, "kentik_save_context", map[string]any{"name": "x", "src_ip": ","}); !res.IsError {
		t.Error("saved an empty IP filter")
	}
}

func TestCompareSitesMetric(t *testing.T) {
	s := newFlowServer()
	res := s.callFlow(t, "kentik_compare_sites", map[string]any{"sites": "AMS", "dimension": "AS_dst", "metric": "client_latency"})
	if !res.IsError || len(s.queries) != 0 {
		t.Errorf("%d queries: %s", len(s.queries), text(t, res))
	}
}
