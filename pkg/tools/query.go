package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerQueryTools(s *server.MCPServer, client *kentik.Client) {
	queryData := mcp.NewTool("kentik_query_data",
		withContextName(),
		mcp.WithDescription("Query Kentik network flow data (topX). Returns JSON results with traffic metrics grouped by dimensions. Includes a human-readable summary table. Use lookback_seconds for relative time or starting_time/ending_time for absolute ranges."),
		mcp.WithString("metric",
			mcp.Required(),
			mcp.Description("Unit of measure: bytes, in_bytes, out_bytes, packets, in_packets, out_packets, tcp_retransmit, fps, unique_src_ip, unique_dst_ip, client_latency, server_latency, appl_latency"),
		),
		mcp.WithString("dimension",
			mcp.Required(),
			mcp.Description("Group-by dimension(s), comma-separated. Common dimensions: "+
				"AS_src, AS_dst (source/dest ASN), "+
				"IP_src, IP_dst (source/dest IP), "+
				"Port_src, Port_dst (source/dest port), "+
				"Proto (protocol), "+
				"Geography_src, Geography_dst (country), "+
				"InterfaceID_src, InterfaceID_dst (interface), "+
				"i_device_id, i_device_site_name (device/site), "+
				"i_src_connect_type_name, i_dst_connect_type_name (connectivity type: backbone, free_pni, transit, ix), "+
				"TopFlow, Traffic"),
		),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Look-back time in seconds (e.g. 3600 for last hour, 86400 for last day). Overrides starting_time/ending_time unless set to 0. Default: 3600"),
		),
		mcp.WithString("starting_time",
			mcp.Description("Fixed start time in 'YYYY-MM-DD HH:mm:00' format. Only used when lookback_seconds is 0."),
		),
		mcp.WithString("ending_time",
			mcp.Description("Fixed end time in 'YYYY-MM-DD HH:mm:00' format. Only used when lookback_seconds is 0."),
		),
		mcp.WithString("device_name",
			mcp.Description("Comma-delimited list of device names to query. Use kentik_search_devices to find device names."),
		),
		mcp.WithBoolean("all_selected",
			mcp.Description("Query all devices, unless devices are given. Default: true. If false, devices must be given."),
		),
		mcp.WithNumber("topx",
			mcp.Description("Number of top results to return (1-40). Default: 8"),
		),
		mcp.WithNumber("depth",
			mcp.Description("Pool size from which topX is determined (25-250). Default: 100"),
		),
		mcp.WithString("outsort",
			mcp.Description("Aggregate to sort results by. E.g. avg_bits_per_sec, p95th_bits_per_sec, max_bits_per_sec. Defaults based on metric."),
		),
		mcp.WithString("filters_json",
			mcp.Description("Optional raw JSON for filters_obj. Use this for complex filters. Format: {\"connector\":\"All\",\"filterGroups\":[{\"connector\":\"All\",\"filters\":[{\"filterField\":\"dst_as\",\"operator\":\"=\",\"filterValue\":\"15169\"}],\"not\":false}]}"),
		),
		mcp.WithString("src_connect_type",
			mcp.Description("Convenience filter: source connectivity type. Values: backbone, free_pni, transit, ix. Comma-separated for multiple (OR)."),
		),
		mcp.WithString("dst_connect_type",
			mcp.Description("Convenience filter: destination connectivity type. Values: backbone, free_pni, transit, ix. Comma-separated for multiple (OR)."),
		),
		mcp.WithString("src_ip",
			mcp.Description("Convenience filter: source IP address (exact match or CIDR). E.g. '10.0.0.1' or '140.82.112.0/24'."),
		),
		mcp.WithString("dst_ip",
			mcp.Description("Convenience filter: destination IP address (exact match or CIDR)."),
		),
		mcp.WithString("port",
			mcp.Description("Convenience filter: destination port number. E.g. '443' or '22'."),
		),
		mcp.WithString("protocol",
			mcp.Description("Convenience filter: IP protocol number. E.g. '6' for TCP, '17' for UDP."),
		),
		mcp.WithString("src_as",
			mcp.Description("Convenience filter: source AS number. E.g. '15169' for Google."),
		),
		mcp.WithString("dst_as",
			mcp.Description("Convenience filter: destination AS number."),
		),
		mcp.WithString("site_name",
			mcp.Description("Convenience shortcut: auto-resolve devices by site name (e.g. 'NYC-DC1'). Searches for active devices at this site and uses them. Overrides device_name."),
		),
		mcp.WithString("device_label",
			mcp.Description("Convenience shortcut: auto-resolve devices by label (e.g. 'border', 'core'). Searches for active devices with this label and uses them. Overrides device_name."),
		),
		mcp.WithString("fast_data",
			mcp.Description("Dataset selection: Auto, Fast, or Full. Default: Auto"),
		),
	)
	s.AddTool(queryData, makeQueryDataHandler(client))

	// Compare tool: runs bytes + fps queries in parallel and shows skew
	queryCompare := mcp.NewTool("kentik_query_compare",
		withContextName(),
		mcp.WithDescription("Compare traffic volume (bytes) vs flow rate (fps) for the same dimension and filters. Returns a combined table showing traffic %, flow %, and skew per row. Useful for identifying flow-heavy vs volume-heavy dimensions. Note: fps = flows per second (L3/L4 flow records), not HTTP requests."),
		mcp.WithString("dimension",
			mcp.Required(),
			mcp.Description("Group-by dimension. E.g. Port_dst, AS_dst, IP_src, InterfaceID_dst, i_dst_connect_type_name"),
		),
		mcp.WithString("device_name",
			mcp.Description("Comma-delimited list of device names to query."),
		),
		mcp.WithString("site_name",
			mcp.Description("Auto-resolve devices by site name. Overrides device_name."),
		),
		mcp.WithString("device_label",
			mcp.Description("Auto-resolve devices by label. Overrides device_name."),
		),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Look-back time in seconds. Default: 86400 (24h)"),
		),
		mcp.WithNumber("topx",
			mcp.Description("Number of top results. Default: 15"),
		),
		mcp.WithNumber("depth",
			mcp.Description("Pool size. Default: 100"),
		),
		mcp.WithString("dst_connect_type",
			mcp.Description("Filter: destination connectivity type. E.g. 'free_pni,transit,ix' for external only."),
		),
		mcp.WithString("src_connect_type",
			mcp.Description("Filter: source connectivity type."),
		),
		mcp.WithString("port",
			mcp.Description("Filter: destination port."),
		),
		mcp.WithString("dst_as",
			mcp.Description("Filter: destination AS number."),
		),
		mcp.WithString("src_as",
			mcp.Description("Filter: source AS number."),
		),
		mcp.WithString("filters_json",
			mcp.Description("Optional raw JSON for complex filters."),
		),
		mcp.WithBoolean("all_selected",
			mcp.Description("Query all devices, unless devices are given. Default: true. If false, devices must be given."),
		),
	)
	s.AddTool(queryCompare, makeQueryCompareHandler(client))

	queryURL := mcp.NewTool("kentik_query_url",
		withContextName(),
		mcp.WithDescription("Generate a Kentik portal URL with Data Explorer configured for the given query parameters. Returns a URL that opens directly in the Kentik portal."),
		mcp.WithString("metric",
			mcp.Required(),
			mcp.Description("Unit of measure: bytes, packets, etc."),
		),
		mcp.WithString("dimension",
			mcp.Required(),
			mcp.Description("Group-by dimension(s), comma-separated"),
		),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Look-back time in seconds. Default: 3600"),
		),
		mcp.WithString("device_name",
			mcp.Description("Comma-delimited list of device names to query"),
		),
		mcp.WithBoolean("all_selected",
			mcp.Description("Query all devices, unless devices are given. Default: true. If false, devices must be given."),
		),
	)
	s.AddTool(queryURL, makeQueryURLHandler(client))
}

func buildQueryObject(request mcp.CallToolRequest) (map[string]interface{}, error) {
	metric, err := request.RequireString("metric")
	if err != nil {
		return nil, err
	}
	dimensionStr, err := request.RequireString("dimension")
	if err != nil {
		return nil, err
	}

	dimensions := []string{}
	for _, d := range strings.Split(dimensionStr, ",") {
		d = strings.TrimSpace(d)
		if d != "" {
			dimensions = append(dimensions, d)
		}
	}

	lookback := 3600.0
	if lb, err := request.RequireFloat("lookback_seconds"); err == nil {
		lookback = lb
	}
	topx := 8.0
	if tx, err := request.RequireFloat("topx"); err == nil {
		topx = tx
	}
	depth := 100.0
	if dp, err := request.RequireFloat("depth"); err == nil {
		depth = dp
	}
	fastData := "Auto"
	if fd, err := request.RequireString("fast_data"); err == nil && fd != "" {
		fastData = fd
	}
	outsort := ""
	if o, err := request.RequireString("outsort"); err == nil && o != "" {
		outsort = o
	}

	if outsort == "" {
		outsort = "avg_bits_per_sec"
		if m, ok := flowMetrics[metric]; ok {
			outsort = "avg_" + m.rate
		} else if metric == "unique_src_ip" || metric == "unique_dst_ip" {
			outsort = "max_ips"
		}
	}

	query := map[string]interface{}{
		"metric":           metric,
		"dimension":        dimensions,
		"topx":             int(topx),
		"depth":            int(depth),
		"fastData":         fastData,
		"outsort":          outsort,
		"lookback_seconds": int(lookback),
		"time_format":      "UTC",
		"hostname_lookup":  true,
	}

	if startTime, err := request.RequireString("starting_time"); err == nil && startTime != "" {
		query["starting_time"] = startTime
		query["lookback_seconds"] = 0
	}
	if endTime, err := request.RequireString("ending_time"); err == nil && endTime != "" {
		query["ending_time"] = endTime
	}

	// Build filters from both raw JSON and convenience params
	filtersObj, err := buildFilters(request)
	if err != nil {
		return nil, err
	}
	if filtersObj != nil {
		query["filters_obj"] = filtersObj
	}

	return query, nil
}

// buildFilters merges raw filters_json with convenience filter parameters. It
// fails if a filter cannot be applied, as results would then be unfiltered.
func buildFilters(request mcp.CallToolRequest) (map[string]interface{}, error) {
	var filterGroups []map[string]interface{}

	// Parse raw filters_json first
	filtersJSON, err := optionalString(request, "filters_json")
	if err != nil {
		return nil, err
	}
	if filtersJSON != "" {
		var raw struct {
			FilterGroups []map[string]interface{} `json:"filterGroups"`
		}
		if err := json.Unmarshal([]byte(filtersJSON), &raw); err != nil {
			return nil, fmt.Errorf("invalid filters_json: %w", err)
		}
		if raw.FilterGroups == nil {
			return nil, errors.New("invalid filters_json: no filterGroups")
		}
		filterGroups = raw.FilterGroups
	}

	// Convenience filters: each becomes a filter group
	convenienceFilters := []struct {
		param string
		field string
	}{
		{"src_connect_type", "i_src_connect_type_name"},
		{"dst_connect_type", "i_dst_connect_type_name"},
		{"src_ip", "inet_src_addr"},
		{"dst_ip", "inet_dst_addr"},
		{"port", "l4_dst_port"},
		{"protocol", "protocol"},
		{"src_as", "src_as"},
		{"dst_as", "dst_as"},
	}

	for _, cf := range convenienceFilters {
		val, err := optionalFilter(request, cf.param)
		if err != nil {
			return nil, err
		}
		if val == "" {
			continue
		}

		// Support comma-separated values as OR
		values := strings.Split(val, ",")
		var filters []map[string]interface{}
		for _, v := range values {
			v = strings.TrimSpace(v)
			if v == "" {
				continue
			}
			op := "="
			// Addresses, with or without a prefix length, only support ILIKE
			if cf.field == "inet_src_addr" || cf.field == "inet_dst_addr" {
				op = "ILIKE"
			}
			filters = append(filters, map[string]interface{}{
				"filterField": cf.field,
				"operator":    op,
				"filterValue": v,
			})
		}

		if len(filters) == 0 {
			return nil, fmt.Errorf("argument %q has no values", cf.param)
		}
		connector := "All"
		if len(filters) > 1 {
			connector = "Any"
		}
		filterGroups = append(filterGroups, map[string]interface{}{
			"connector": connector,
			"filters":   filters,
			"not":       false,
		})
	}

	if len(filterGroups) == 0 {
		return nil, nil
	}

	return map[string]interface{}{
		"connector":    "All",
		"filterGroups": filterGroups,
	}, nil
}

func makeQueryDataHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		query, err := buildQueryObject(request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		selectDevices(query, devices)

		body := map[string]interface{}{
			"queries": []map[string]interface{}{
				{
					"query":       query,
					"bucket":      "Left +Y Axis",
					"bucketIndex": 0,
					"isOverlay":   false,
				},
			},
		}

		data, err := client.Query(ctx, "/topXdata", body)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to query data: %v", err)), nil
		}

		summary := summarizeQueryResults(data, query)
		return mcp.NewToolResultText(summary), nil
	})
}

// withDevices determines the devices to query from the request, and passes
// them to h as comma-separated names. If the request does not name any, these
// are all active devices. The request includes the parameters of the saved
// context that it names, if any.
func withDevices(client *kentik.Client, h func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error)) server.ToolHandlerFunc {
	return withContext(contextDevices|contextFilters, withRequestedDevices(client, h))
}

func withRequestedDevices(client *kentik.Client, h func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error)) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		devices, warning, err := requestedDevices(ctx, client, request)
		if err != nil {
			return addWarning(mcp.NewToolResultError(err.Error()), warning), nil
		}
		res, err := h(ctx, request, devices)
		if err != nil {
			return nil, err
		}
		return addWarning(res, warning), nil
	}
}

// selectDevices limits query to devices, as passed by withDevices. It names
// them even to query all, as the API otherwise fails with "The device_name is
// required", despite all_selected.
func selectDevices(query map[string]interface{}, devices string) {
	query["all_selected"] = false
	query["device_name"] = devices
}

func requestedDevices(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (devices, warning string, err error) {
	values := make(map[string]string)
	for _, key := range []string{"site_name", "device_label", "device_name"} {
		if values[key], err = optionalString(request, key); err != nil {
			return "", "", err
		}
	}

	for _, r := range []struct {
		key     string
		resolve func(context.Context, *kentik.Client, string) ([]string, string, error)
	}{
		{"site_name", resolveDevicesBySite},
		{"device_label", resolveDevicesByLabel},
	} {
		value := values[r.key]
		if value == "" {
			continue
		}
		names, warning, err := r.resolve(ctx, client, value)
		if err != nil {
			return "", warning, fmt.Errorf("failed to resolve %s '%s': %w", r.key, value, err)
		}
		if len(names) == 0 {
			return "", warning, fmt.Errorf("no devices match %s '%s'", r.key, value)
		}
		return strings.Join(names, ","), warning, nil
	}

	if devices := values["device_name"]; devices != "" {
		return devices, "", nil
	}
	if request.GetArguments()["all_selected"] != nil {
		all, err := request.RequireBool("all_selected")
		if err != nil {
			return "", "", err
		}
		if !all {
			return "", "", errors.New("all_selected is false, but no devices were given")
		}
	}
	names, warning, err := resolveDevices(ctx, client, func(device) bool { return true })
	if err != nil {
		return "", warning, fmt.Errorf("failed to find devices to query: %w", err)
	}
	if len(names) == 0 {
		return "", warning, errors.New("there are no devices to query")
	}
	return strings.Join(names, ","), warning, nil
}

// optionalString gets an argument that is empty if absent. Unlike when
// ignoring errors of RequireString, a value of the wrong type is an error.
func optionalString(request mcp.CallToolRequest, key string) (string, error) {
	if request.GetArguments()[key] == nil {
		return "", nil
	}
	s, err := request.RequireString(key)
	return strings.TrimSpace(s), err
}

// optionalFilter is like optionalString, but also accepts numbers, e.g. for
// ports and AS numbers.
func optionalFilter(request mcp.CallToolRequest, key string) (string, error) {
	switch v := request.GetArguments()[key].(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), nil
	case int:
		return strconv.Itoa(v), nil
	}
	return optionalString(request, key)
}

// resolveDevicesBySite returns the names of active devices matching the site.
func resolveDevicesBySite(ctx context.Context, client *kentik.Client, siteName string) (names []string, warning string, err error) {
	siteName = strings.ToLower(siteName)
	return resolveDevices(ctx, client, func(d device) bool {
		return strings.Contains(strings.ToLower(d.Site.Name), siteName)
	})
}

// resolveDevicesByLabel returns the names of active devices matching the label.
func resolveDevicesByLabel(ctx context.Context, client *kentik.Client, label string) (names []string, warning string, err error) {
	label = strings.ToLower(label)
	return resolveDevices(ctx, client, func(d device) bool {
		for _, l := range d.Labels {
			if strings.Contains(strings.ToLower(l.Name), label) {
				return true
			}
		}
		return false
	})
}

func resolveDevices(ctx context.Context, client *kentik.Client, match func(device) bool) (names []string, warning string, err error) {
	devices, warning, err := listDevices(ctx, client)
	if err != nil {
		return nil, "", err
	}
	var inactive []string // statuses of devices that only match otherwise
	for _, d := range devices {
		if !match(d) {
			continue
		}
		if d.active() {
			names = append(names, d.Name)
		} else if !slices.Contains(inactive, d.Status) {
			inactive = append(inactive, d.Status)
		}
	}
	if len(names) == 0 && len(inactive) > 0 {
		return nil, warning, fmt.Errorf("matching devices are inactive (status %q)", inactive)
	}
	return names, warning, nil
}

// makeQueryCompareHandler runs bytes + fps queries and produces a skew table.
func makeQueryCompareHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		// Build base query for bytes
		bytesQuery, err := buildCompareQuery(request, "bytes")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		fpsQuery, err := buildCompareQuery(request, "fps")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		selectDevices(bytesQuery, devices)
		selectDevices(fpsQuery, devices)

		mkBody := func(q map[string]interface{}) map[string]interface{} {
			return map[string]interface{}{
				"queries": []map[string]interface{}{
					{"query": q, "bucket": "Left +Y Axis", "bucketIndex": 0, "isOverlay": false},
				},
			}
		}

		// Run both queries
		bytesData, err := client.Query(ctx, "/topXdata", mkBody(bytesQuery))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Bytes query failed: %v", err)), nil
		}
		fpsData, err := client.Query(ctx, "/topXdata", mkBody(fpsQuery))
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("FPS query failed: %v", err)), nil
		}

		// Parse results
		type resultRow struct {
			Key string
			Bps float64
			Fps float64
		}

		parseResults := func(data json.RawMessage, valKey string) map[string]float64 {
			var resp struct {
				Results []struct {
					Data []map[string]interface{} `json:"data"`
				} `json:"results"`
			}
			m := make(map[string]float64)
			if err := json.Unmarshal(data, &resp); err != nil || len(resp.Results) == 0 {
				return m
			}
			for _, entry := range resp.Results[0].Data {
				key := fmt.Sprintf("%v", entry["key"])
				if v, ok := entry[valKey].(float64); ok {
					m[key] = v
				}
			}
			return m
		}

		bytesMap := parseResults(bytesData, "avg_bits_per_sec")
		fpsMap := parseResults(fpsData, "avg_flows_per_sec")

		// Merge keys
		allKeys := make(map[string]bool)
		for k := range bytesMap {
			allKeys[k] = true
		}
		for k := range fpsMap {
			allKeys[k] = true
		}

		totalBytes := 0.0
		totalFps := 0.0
		for _, v := range bytesMap {
			totalBytes += v
		}
		for _, v := range fpsMap {
			totalFps += v
		}

		// Build rows sorted by bytes
		type row struct {
			Key      string
			Bps      float64
			Fps      float64
			BytesPct float64
			FpsPct   float64
			Skew     float64
		}
		var rows []row
		for k := range allKeys {
			bps := bytesMap[k]
			fps := fpsMap[k]
			bpct := 0.0
			fpct := 0.0
			if totalBytes > 0 {
				bpct = bps / totalBytes * 100
			}
			if totalFps > 0 {
				fpct = fps / totalFps * 100
			}
			rows = append(rows, row{k, bps, fps, bpct, fpct, fpct - bpct})
		}
		// Sort by bytes descending
		for i := 0; i < len(rows); i++ {
			for j := i + 1; j < len(rows); j++ {
				if rows[j].Bps > rows[i].Bps {
					rows[i], rows[j] = rows[j], rows[i]
				}
			}
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("## Volume vs Flows Comparison (%d keys)\n\n", len(rows)))
		sb.WriteString(fmt.Sprintf("| %-50s | %14s | %8s | %10s | %8s | %8s |\n",
			"Key", "Avg bps", "Vol %", "Avg FPS", "Flow %", "Skew"))
		sb.WriteString("|" + strings.Repeat("-", 52) + "|" + strings.Repeat("-", 16) +
			"|" + strings.Repeat("-", 10) + "|" + strings.Repeat("-", 12) +
			"|" + strings.Repeat("-", 10) + "|" + strings.Repeat("-", 10) + "|\n")

		for _, r := range rows {
			key := r.Key
			if len(key) > 50 {
				key = key[:47] + "..."
			}
			sign := "+"
			if r.Skew < 0 {
				sign = ""
			}
			flag := ""
			if r.Skew > 5 || r.Skew < -5 {
				flag = " ⚠️"
			}
			sb.WriteString(fmt.Sprintf("| %-50s | %14s | %7.1f%% | %10s | %7.1f%% | %s%5.1f%%%s |\n",
				key, formatBitsPerSec(r.Bps), r.BytesPct,
				formatRate(r.Fps, "fps"), r.FpsPct,
				sign, r.Skew, flag))
		}

		sb.WriteString(fmt.Sprintf("| %-50s | %14s | %7s | %10s | %7s | %8s |\n",
			"**TOTAL**", formatBitsPerSec(totalBytes), "100.0%",
			formatRate(totalFps, "fps"), "100.0%", ""))

		return mcp.NewToolResultText(sb.String()), nil
	})
}

func buildCompareQuery(request mcp.CallToolRequest, metric string) (map[string]interface{}, error) {
	dimensionStr, err := request.RequireString("dimension")
	if err != nil {
		return nil, err
	}
	dimensions := []string{}
	for _, d := range strings.Split(dimensionStr, ",") {
		d = strings.TrimSpace(d)
		if d != "" {
			dimensions = append(dimensions, d)
		}
	}

	lookback := 86400.0
	if lb, err := request.RequireFloat("lookback_seconds"); err == nil {
		lookback = lb
	}
	topx := 15.0
	if tx, err := request.RequireFloat("topx"); err == nil {
		topx = tx
	}
	depth := 100.0
	if dp, err := request.RequireFloat("depth"); err == nil {
		depth = dp
	}

	outsort := "avg_bits_per_sec"
	if metric == "fps" {
		outsort = "avg_flows_per_sec"
	}

	query := map[string]interface{}{
		"metric":           metric,
		"dimension":        dimensions,
		"topx":             int(topx),
		"depth":            int(depth),
		"fastData":         "Auto",
		"outsort":          outsort,
		"lookback_seconds": int(lookback),
		"time_format":      "UTC",
		"hostname_lookup":  true,
	}

	filtersObj, err := buildFilters(request)
	if err != nil {
		return nil, err
	}
	if filtersObj != nil {
		query["filters_obj"] = filtersObj
	}

	return query, nil
}

// summarizeQueryResults produces a human-readable summary table from query results.
func summarizeQueryResults(data json.RawMessage, query map[string]interface{}) string {
	var resp struct {
		Results []struct {
			Bucket string                   `json:"bucket"`
			Data   []map[string]interface{} `json:"data"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return formatJSON(data)
	}

	if len(resp.Results) == 0 || len(resp.Results[0].Data) == 0 {
		return "No results returned.\n\n" + formatJSON(data)
	}

	metric, _ := query["metric"].(string)
	entries := resp.Results[0].Data

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("## Query Results (%d rows)\n\n", len(entries)))

	// Select columns based on the metric to avoid picking wrong ones
	type colDef struct {
		key    string
		header string
	}

	var preferredCols []colDef
	if metric == "unique_src_ip" || metric == "unique_dst_ip" {
		preferredCols = []colDef{{"max_ips", "Max IPs"}}
	} else {
		m, ok := flowMetrics[metric]
		if !ok {
			m = flowMetrics["bytes"]
		}
		unit := "bps"
		if metric == "fps" {
			unit = "FPS"
		} else if strings.Contains(metric, "packets") {
			unit = "PPS"
		}
		preferredCols = []colDef{
			{"avg_" + m.rate, "Avg " + unit},
			{"p95th_" + m.rate, "P95 " + unit},
			{"max_" + m.rate, "Max " + unit},
		}
	}

	// Only include columns that exist in the data
	var activeCols []colDef
	for _, col := range preferredCols {
		if _, ok := entries[0][col.key]; ok {
			activeCols = append(activeCols, col)
		}
	}
	// Fallback: if none of preferred cols exist, pick any 3 that do
	if len(activeCols) == 0 {
		allCols := []colDef{
			{"avg_bits_per_sec", "Avg bps"}, {"p95th_bits_per_sec", "P95 bps"}, {"max_bits_per_sec", "Max bps"},
			{"avg_pkts_per_sec", "Avg PPS"}, {"avg_flows_per_sec", "Avg FPS"}, {"max_ips", "Max IPs"},
		}
		for _, col := range allCols {
			if _, ok := entries[0][col.key]; ok {
				activeCols = append(activeCols, col)
				if len(activeCols) >= 3 {
					break
				}
			}
		}
	}

	// The first active column is used for percentages
	sortCol := ""
	if len(activeCols) > 0 {
		sortCol = activeCols[0].key
	}

	// Calculate totals
	totals := make(map[string]float64)
	for _, entry := range entries {
		for _, col := range activeCols {
			if v, ok := entry[col.key].(float64); ok {
				totals[col.key] += v
			}
		}
	}

	// Header
	sb.WriteString(fmt.Sprintf("| %-55s", "Key"))
	for _, col := range activeCols {
		sb.WriteString(fmt.Sprintf(" | %14s", col.header))
	}
	sb.WriteString(" | % Total |\n")
	sb.WriteString("|" + strings.Repeat("-", 56))
	for range activeCols {
		sb.WriteString("|" + strings.Repeat("-", 16))
	}
	sb.WriteString("|---------|\n")

	// Rows
	for _, entry := range entries {
		key := fmt.Sprintf("%v", entry["key"])
		if len(key) > 55 {
			key = key[:52] + "..."
		}
		sb.WriteString(fmt.Sprintf("| %-55s", key))
		for _, col := range activeCols {
			v, _ := entry[col.key].(float64)
			sb.WriteString(fmt.Sprintf(" | %14s", formatRate(v, metric)))
		}
		// Percentage based on first column
		if sortCol != "" && totals[sortCol] > 0 {
			v, _ := entry[sortCol].(float64)
			pct := v / totals[sortCol] * 100
			sb.WriteString(fmt.Sprintf(" | %6.2f%% |", pct))
		} else {
			sb.WriteString(" |         |")
		}
		sb.WriteString("\n")
	}

	// Total row
	sb.WriteString(fmt.Sprintf("| %-55s", "**TOTAL**"))
	for _, col := range activeCols {
		sb.WriteString(fmt.Sprintf(" | %14s", formatRate(totals[col.key], metric)))
	}
	sb.WriteString(" |  100.0% |\n\n")

	// Raw JSON in collapsible
	sb.WriteString("<details><summary>Raw JSON</summary>\n\n```json\n")
	sb.WriteString(formatJSON(data))
	sb.WriteString("\n```\n</details>\n")

	return sb.String()
}

// formatRate formats a numeric rate value with appropriate units.
func formatRate(v float64, metric string) string {
	switch {
	case strings.Contains(metric, "bytes") || metric == "bytes":
		return formatBitsPerSec(v)
	default:
		if v >= 1e6 {
			return fmt.Sprintf("%.2fM", v/1e6)
		}
		if v >= 1e3 {
			return fmt.Sprintf("%.2fK", v/1e3)
		}
		return fmt.Sprintf("%.2f", v)
	}
}

func formatBitsPerSec(bps float64) string {
	if bps >= 1e12 {
		return fmt.Sprintf("%.2f Tbps", bps/1e12)
	}
	if bps >= 1e9 {
		return fmt.Sprintf("%.2f Gbps", bps/1e9)
	}
	if bps >= 1e6 {
		return fmt.Sprintf("%.2f Mbps", bps/1e6)
	}
	if bps >= 1e3 {
		return fmt.Sprintf("%.2f Kbps", bps/1e3)
	}
	return fmt.Sprintf("%.2f bps", bps)
}

func makeQueryURLHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		query, err := buildQueryObject(request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		selectDevices(query, devices)
		query["viz_type"] = "stackedArea"

		body := map[string]interface{}{
			"queries": []map[string]interface{}{
				{
					"query":       query,
					"bucket":      "Left +Y Axis",
					"bucketIndex": 0,
					"isOverlay":   false,
				},
			},
		}

		data, err := client.Query(ctx, "/url", body)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get query URL: %v", err)), nil
		}
		return mcp.NewToolResultText(string(data)), nil
	})
}
