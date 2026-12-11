package tools_test

import (
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

// TestLive runs read-only tools against the real Kentik API, to check what
// the fake responses in the other tests assume. To run it, set KENTIK_EMAIL,
// KENTIK_API_TOKEN and, for the EU, KENTIK_REGION:
//
//	KENTIK_LIVE_TEST=1 go test ./pkg/tools -run TestLive -v
//
// It changes nothing, but generates a Data Explorer link. It makes about 65
// requests, and logs counts and device statuses only, unless a tool fails.
func TestLive(t *testing.T) {
	if os.Getenv("KENTIK_LIVE_TEST") == "" {
		t.Skip("KENTIK_LIVE_TEST is not set")
	}
	cfg := kentik.Config{
		Email:    os.Getenv("KENTIK_EMAIL"),
		APIToken: os.Getenv("KENTIK_API_TOKEN"),
		Region:   os.Getenv("KENTIK_REGION"),
	}
	if cfg.Email == "" || cfg.APIToken == "" {
		t.Fatal("KENTIK_EMAIL and KENTIK_API_TOKEN must be set")
	}
	c := connectWith(t, cfg)

	call := func(t *testing.T, tool string, args map[string]any) string {
		t.Helper()
		var req mcp.CallToolRequest
		req.Params.Name = tool
		req.Params.Arguments = args
		res, err := c.CallTool(t.Context(), req)
		if err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if res.IsError {
			t.Fatalf("%s: %s", tool, text(t, res))
		}
		return res.Content[0].(mcp.TextContent).Text
	}
	type object map[string]json.RawMessage
	str := func(o object, key string) string {
		var s string
		_ = json.Unmarshal(o[key], &s)
		return s
	}
	// list returns the objects in a list response, which must have the key.
	list := func(t *testing.T, tool string, args map[string]any, key string) []object {
		t.Helper()
		var resp map[string]json.RawMessage
		if err := json.Unmarshal([]byte(call(t, tool, args)), &resp); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		if _, ok := resp[key]; !ok {
			t.Fatalf("%s: no %q in response", tool, key)
		}
		var objects []object
		if err := json.Unmarshal(resp[key], &objects); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		t.Logf("%s: %d", tool, len(objects))
		return objects
	}

	var active object
	t.Run("devices", func(t *testing.T) {
		statuses := make(map[string]int)
		for _, d := range list(t, "kentik_list_devices", nil, "devices") {
			status := str(d, "deviceStatus")
			statuses[status]++
			if status == "V" && active == nil {
				active = d
			}
		}
		t.Logf("device statuses: %v", statuses)
		if active == nil {
			t.Fatal(`no device has status "V", which the tools take to mean active`)
		}
		if str(active, "deviceName") == "" {
			t.Error("device has no deviceName")
		}
		call(t, "kentik_get_device", map[string]any{"device_id": str(active, "id")})

		var site struct{ SiteName string }
		_ = json.Unmarshal(active["site"], &site)
		if site.SiteName == "" {
			t.Log("the device has no site to query")
			return
		}
		call(t, "kentik_query_toptalkers", map[string]any{"rank_by": "dst_asn", "site_name": site.SiteName})
	})

	t.Run("interfaces", func(t *testing.T) {
		if active == nil {
			t.Skip("no active device")
		}
		id := str(active, "id")
		ifaces := list(t, "kentik_list_interfaces", map[string]any{"device_id": id}, "interfaces")
		for _, i := range ifaces {
			if str(i, "deviceId") != id {
				t.Fatal("the device filter returned an interface of another device")
			}
		}
		if len(ifaces) > 0 {
			call(t, "kentik_get_interface", map[string]any{"device_id": id, "interface_id": str(ifaces[0], "id")})
		}
		call(t, "kentik_list_all_interfaces", nil)
	})

	for _, r := range []struct{ listTool, key, getTool, idArg string }{
		{"kentik_list_labels", "labels", "kentik_get_label", "label_id"},
		{"kentik_list_sites", "sites", "kentik_get_site", "site_id"},
		{"kentik_list_users", "users", "kentik_get_user", "user_id"},
		{"kentik_list_tags", "flowTags", "kentik_get_tag", "tag_id"},
	} {
		t.Run(r.key, func(t *testing.T) {
			if objects := list(t, r.listTool, nil, r.key); len(objects) > 0 {
				call(t, r.getTool, map[string]any{r.idArg: str(objects[0], "id")})
			}
		})
	}

	t.Run("alerts", func(t *testing.T) {
		got := call(t, "kentik_list_alerts", map[string]any{"lookback_minutes": 1440, "limit": 1})
		if m := regexp.MustCompile(`(?m)\| ([0-9a-f-]{36}) \|$`).FindStringSubmatch(got); m != nil {
			got := call(t, "kentik_investigate_alert", map[string]any{"alert_id": m[1]})
			if strings.Contains(got, "API error") {
				t.Error(got)
			}
		} else {
			t.Log("there is no alert to investigate")
		}
	})
	t.Run("audit log", func(t *testing.T) {
		call(t, "kentik_audit_log", nil)
	})
	t.Run("capacity plans", func(t *testing.T) {
		if plans := list(t, "kentik_list_capacity_plans", nil, "capacity"); len(plans) > 0 {
			call(t, "kentik_get_capacity_plan", map[string]any{"plan_id": str(plans[0], "id")})
		}
	})
	t.Run("costs", func(t *testing.T) {
		call(t, "kentik_list_cost_providers", nil)
		call(t, "kentik_transit_cost", nil)
	})
	t.Run("BGP", func(t *testing.T) {
		if monitors := list(t, "kentik_list_bgp_monitors", nil, "monitors"); len(monitors) > 0 {
			call(t, "kentik_get_bgp_monitor", map[string]any{"monitor_id": str(monitors[0], "id")})
		}
		const prefix = "8.8.8.0/24"
		call(t, "kentik_get_bgp_metrics", map[string]any{"prefix": prefix})
		call(t, "kentik_get_bgp_routes", map[string]any{"prefix": prefix})
	})
	t.Run("cloud exports", func(t *testing.T) {
		call(t, "kentik_list_cloud_exports", nil)
	})
	// Flow queries, of all devices. Run them all, as they can fail separately.
	for tool, args := range map[string]map[string]any{
		"kentik_query_data":             {"metric": "bytes", "dimension": "AS_dst"},
		"kentik_query_compare":          {"dimension": "AS_dst"},
		"kentik_query_toptalkers":       {"rank_by": "dst_port", "port": 443},
		"kentik_peering_candidates":     {},
		"kentik_query_changes":          {"dimension": "AS_dst"},
		"kentik_query_timeseries":       {"dimension": "AS_dst"},
		"kentik_capacity_plan":          {},
		"kentik_get_interface_counters": {},
		"kentik_query_url":              {"metric": "bytes", "dimension": "AS_dst"},
	} {
		t.Run(tool, func(t *testing.T) {
			// Some tools report errors as part of the result.
			if got := call(t, tool, args); strings.Contains(got, "API error") {
				t.Error(got)
			}
		})
	}
}
