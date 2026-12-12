package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

// maxDepth is the most rows the Query API returns.
const maxDepth = 250

// ingestDelay is how long flows may take to show up in queries. The tools that
// look at traffic over time leave out newer ones, as it would appear to drop.
const ingestDelay = 5 * time.Minute

// queryTimeFormat is the format of times in flow queries, which are in UTC.
const queryTimeFormat = "2006-01-02 15:04:05"

// flowMetric describes how the Query API returns a metric.
type flowMetric struct {
	rate   string // suffix of the aggregates, e.g. of avg_bits_per_sec
	column string // to aggregate for time series
}

var flowMetrics = map[string]flowMetric{
	"bytes":       {"bits_per_sec", "f_sum_both_bytes"},
	"in_bytes":    {"in_bits_per_sec", "f_sum_in_bytes"},
	"out_bytes":   {"out_bits_per_sec", "f_sum_out_bytes"},
	"packets":     {"pkts_per_sec", "f_sum_both_pkts"},
	"in_packets":  {"in_pkts_per_sec", "f_sum_in_pkts"},
	"out_packets": {"out_pkts_per_sec", "f_sum_out_pkts"},
	"fps":         {rate: "flows_per_sec"},
}

// flowQuery returns a query for withDevices handlers. Its time range must
// still be set. Filters come from the request.
func flowQuery(request mcp.CallToolRequest, devices, metric string, dimensions []string, depth int) (map[string]interface{}, error) {
	query := map[string]interface{}{
		"metric":          metric,
		"dimension":       dimensions,
		"topx":            min(depth, 40),
		"depth":           max(depth, 25),
		"fastData":        "Auto",
		"outsort":         "avg_" + flowMetrics[metric].rate,
		"time_format":     "UTC",
		"hostname_lookup": true,
	}
	filters, err := buildFilters(request)
	if err != nil {
		return nil, err
	}
	if filters != nil {
		query["filters_obj"] = filters
	}
	selectDevices(query, devices)
	return query, nil
}

// setWindow limits query to the time from start to end.
func setWindow(query map[string]interface{}, start, end time.Time) {
	query["lookback_seconds"] = 0
	query["starting_time"] = start.UTC().Format(queryTimeFormat)
	query["ending_time"] = end.UTC().Format(queryTimeFormat)
}

// flowRow is a row of a query result, which has the key "key", the values of
// the dimensions and the aggregates.
type flowRow map[string]interface{}

func (r flowRow) key() string { return fmt.Sprint(r["key"]) }

func (r flowRow) float(name string) float64 {
	f, _ := r[name].(float64)
	return f
}

// topX runs a flow query.
func topX(ctx context.Context, client *kentik.Client, query map[string]interface{}) ([]flowRow, error) {
	data, err := client.Query(ctx, "/topXdata", map[string]interface{}{
		"queries": []map[string]interface{}{
			{"query": query, "bucket": "Left +Y Axis", "bucketIndex": 0, "isOverlay": false},
		},
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Results []struct {
			Data []flowRow `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse query result: %w", err)
	}
	if len(resp.Results) == 0 { // not even empty ones
		return nil, fmt.Errorf("unexpected query result: %.500s", data)
	}
	return resp.Results[0].Data, nil
}

// requestedDimensions splits the dimension argument.
func requestedDimensions(request mcp.CallToolRequest, def string) ([]string, error) {
	s, err := optionalString(request, "dimension")
	if err != nil {
		return nil, err
	}
	var dimensions []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(d); d != "" {
			dimensions = append(dimensions, d)
		}
	}
	if len(dimensions) == 0 {
		if def == "" {
			return nil, errors.New("dimension is required")
		}
		dimensions = []string{def}
	}
	return dimensions, nil
}

// optionalInt gets an integer argument that is def if absent.
func optionalInt(request mcp.CallToolRequest, key string, def, low, high int) (int, error) {
	if request.GetArguments()[key] == nil {
		return def, nil
	}
	f, err := request.RequireFloat(key)
	if err != nil {
		return 0, err
	}
	if !(f >= float64(low) && f <= float64(high)) || f != math.Trunc(f) {
		return 0, fmt.Errorf("%s must be a whole number from %d to %d", key, low, high)
	}
	return int(f), nil
}

// optionalChoice gets an argument that must be one of the choices, the first
// of which is the default.
func optionalChoice(request mcp.CallToolRequest, key string, choices ...string) (string, error) {
	s, err := optionalString(request, key)
	if err != nil {
		return "", err
	}
	if s == "" {
		return choices[0], nil
	}
	for _, c := range choices {
		if strings.EqualFold(s, c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("%s must be one of: %s", key, strings.Join(choices, ", "))
}

// optionalQueryTime gets a time argument in UTC, to the minute. It is zero if
// absent.
func optionalQueryTime(request mcp.CallToolRequest, key string) (time.Time, error) {
	s, err := optionalString(request, key)
	if err != nil || s == "" {
		return time.Time{}, err
	}
	for _, layout := range []string{queryTimeFormat, "2006-01-02 15:04", time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Truncate(time.Minute), nil
		}
	}
	return time.Time{}, fmt.Errorf("%s must be a UTC time like '2025-01-31 15:04:00'", key)
}

// truncate shortens s to n characters, and escapes it for a table cell.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		s = string(r[:n-3]) + "..."
	}
	return tableCell(s)
}

// withQueryFilters adds the arguments that select devices and filter flows.
func withQueryFilters() mcp.ToolOption {
	options := []mcp.ToolOption{
		withContextName(),
		mcp.WithString("device_name", mcp.Description("Comma-delimited list of device names to query. Default: all active devices.")),
		mcp.WithString("site_name", mcp.Description("Auto-resolve devices by site name. Overrides device_name.")),
		mcp.WithString("device_label", mcp.Description("Auto-resolve devices by label. Overrides device_name.")),
		mcp.WithString("src_connect_type", mcp.Description("Filter: source connectivity type, e.g. 'transit' or 'free_pni,ix'.")),
		mcp.WithString("dst_connect_type", mcp.Description("Filter: destination connectivity type, e.g. 'transit' or 'free_pni,ix'.")),
		mcp.WithString("src_ip", mcp.Description("Filter: source IP address or CIDR.")),
		mcp.WithString("dst_ip", mcp.Description("Filter: destination IP address or CIDR.")),
		mcp.WithString("port", mcp.Description("Filter: destination port.")),
		mcp.WithString("protocol", mcp.Description("Filter: IP protocol number.")),
		mcp.WithString("src_as", mcp.Description("Filter: source AS number.")),
		mcp.WithString("dst_as", mcp.Description("Filter: destination AS number.")),
		mcp.WithString("filters_json", mcp.Description("Optional raw JSON for complex filters, as for kentik_query_data.")),
	}
	return func(t *mcp.Tool) {
		for _, o := range options {
			o(t)
		}
	}
}
