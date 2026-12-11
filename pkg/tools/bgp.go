package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const bgpPath = "/bgp_monitoring/v202210"

func registerBGPTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_list_bgp_monitors",
		mcp.WithDescription("List all BGP monitors in Kentik, with the prefixes they watch, the allowed origin ASNs and upstreams, and their status."),
	), makeListBGPMonitorsHandler(client))

	s.AddTool(mcp.NewTool("kentik_get_bgp_monitor",
		mcp.WithDescription("Get the configuration of a BGP monitor."),
		mcp.WithString("monitor_id", mcp.Required(), mcp.Description("The ID of the BGP monitor")),
	), makeGetBGPMonitorHandler(client))

	s.AddTool(mcp.NewTool("kentik_get_bgp_metrics",
		mcp.WithDescription("Check if a prefix was reachable on the internet, and how often its BGP paths changed. Shows reachability (% of vantage points that see the prefix) and path changes over time. The prefix needs no BGP monitor."),
		mcp.WithString("prefix", mcp.Required(), mcp.Description("Prefix longer than /14, e.g. '192.0.2.0/24' or '2001:db8::/32'")),
		mcp.WithString("start_time", mcp.Description("Start time in RFC3339 format, e.g. 2025-01-01T00:00:00Z. Default: 24 hours before end_time")),
		mcp.WithString("end_time", mcp.Description("End time in RFC3339 format. Default: now")),
		mcp.WithBoolean("include_covered", mcp.Description("Also include more specific prefixes. Default: false")),
	), makeGetBGPMetricsHandler(client))

	s.AddTool(mcp.NewTool("kentik_get_bgp_routes",
		mcp.WithDescription("Get the BGP routes to a prefix as seen by vantage points on the internet: origin ASNs, RPKI status, upstreams and AS paths. Set compare_time to find out if the origin or the paths changed between two times, e.g. because of a hijack, route leak or outage. The prefix needs no BGP monitor."),
		mcp.WithString("prefix", mcp.Required(), mcp.Description("Prefix longer than /14, e.g. '192.0.2.0/24' or '2001:db8::/32'")),
		mcp.WithString("time", mcp.Description("Time in RFC3339 format, e.g. 2025-01-01T00:00:00Z. Default: now")),
		mcp.WithString("compare_time", mcp.Description("Earlier time in RFC3339 format to compare the routes with")),
		mcp.WithBoolean("include_covered", mcp.Description("Also include more specific prefixes. Default: false")),
		mcp.WithBoolean("check_rpki", mcp.Description("Check the RPKI status of the routes. Default: true")),
	), makeGetBGPRoutesHandler(client))
}

func makeListBGPMonitorsHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		data, err := client.V6(ctx, "GET", bgpPath+"/monitors", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list BGP monitors: %v", err)), nil
		}
		return listResult(data, "BGP monitors"), nil
	}
}

// listResult returns a V6 list response as JSON, and warns if it is incomplete.
func listResult(data json.RawMessage, what string) *mcp.CallToolResult {
	var resp struct {
		InvalidCount int `json:"invalidCount"`
	}
	_ = json.Unmarshal(data, &resp)
	return addWarning(mcp.NewToolResultText(formatJSON(data)), incompleteWarning(resp.InvalidCount, what))
}

func makeGetBGPMonitorHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := requireID(request, "monitor_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6(ctx, "GET", bgpPath+"/monitors/"+url.PathEscape(id), nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get BGP monitor: %v", err)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}

type nlri struct {
	AFI    string `json:"afi"`
	SAFI   string `json:"safi"`
	Prefix string `json:"prefix"`
}

// requestedPrefix gets the prefix argument as the target of a BGP request.
func requestedPrefix(request mcp.CallToolRequest) (nlri, error) {
	s, err := request.RequireString("prefix")
	if err != nil {
		return nlri{}, err
	}
	p, err := netip.ParsePrefix(strings.TrimSpace(s))
	if err != nil {
		return nlri{}, fmt.Errorf("prefix must be like '192.0.2.0/24' or '2001:db8::/32': %w", err)
	}
	if p.Bits() <= 14 {
		return nlri{}, errors.New("prefix must be longer than /14")
	}
	target := nlri{AFI: "AFI_IP4", SAFI: "SAFI_UNICAST", Prefix: p.Masked().String()}
	if p.Addr().Is6() {
		target.AFI = "AFI_IP6"
	}
	return target, nil
}

// optionalTime gets an argument in RFC3339 format that is def if absent.
func optionalTime(request mcp.CallToolRequest, key string, def time.Time) (time.Time, error) {
	s, err := optionalString(request, key)
	if err != nil || s == "" {
		return def, err
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s must be in RFC3339 format, e.g. 2025-01-01T00:00:00Z", key)
	}
	return t, nil
}

// optionalBool gets an argument that is def if absent.
func optionalBool(request mcp.CallToolRequest, key string, def bool) (bool, error) {
	if request.GetArguments()[key] == nil {
		return def, nil
	}
	return request.RequireBool(key)
}

func makeGetBGPMetricsHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := bgpMetrics(ctx, client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

func bgpMetrics(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (string, error) {
	target, err := requestedPrefix(request)
	if err != nil {
		return "", err
	}
	end, err := optionalTime(request, "end_time", time.Now())
	if err != nil {
		return "", err
	}
	start, err := optionalTime(request, "start_time", end.Add(-24*time.Hour))
	if err != nil {
		return "", err
	}
	if !start.Before(end) {
		return "", errors.New("start_time must be before end_time")
	}
	covered, err := optionalBool(request, "include_covered", false)
	if err != nil {
		return "", err
	}

	data, err := client.V6(ctx, "POST", bgpPath+"/metrics", map[string]interface{}{
		"startTime":      start.UTC().Format(time.RFC3339),
		"endTime":        end.UTC().Format(time.RFC3339),
		"target":         target,
		"includeCovered": covered,
		"metrics":        []string{"BGP_METRIC_TYPE_REACHABILITY", "BGP_METRIC_TYPE_PATH_CHANGES"},
	})
	if err != nil {
		return "", fmt.Errorf("failed to get BGP metrics: %w", err)
	}
	var resp struct {
		Metrics []struct {
			Timestamp    time.Time `json:"timestamp"`
			NLRI         nlri      `json:"nlri"`
			Reachability *float64  `json:"reachability"`
			PathChanges  *int64    `json:"pathChanges"`
		} `json:"metrics"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("failed to parse BGP metrics: %w", err)
	}
	if len(resp.Metrics) == 0 {
		return fmt.Sprintf("Kentik has no BGP metrics for %s in this time range.", target.Prefix), nil
	}

	type sample struct {
		time  time.Time
		value float64
	}
	type stats struct{ reach, changes []sample }
	byPrefix := make(map[string]*stats)
	for _, m := range resp.Metrics {
		s := byPrefix[m.NLRI.Prefix]
		if s == nil {
			s = &stats{}
			byPrefix[m.NLRI.Prefix] = s
		}
		if m.Reachability != nil {
			s.reach = append(s.reach, sample{m.Timestamp, *m.Reachability})
		}
		if m.PathChanges != nil {
			s.changes = append(s.changes, sample{m.Timestamp, float64(*m.PathChanges)})
		}
	}

	utc := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") }
	byTime := func(a, b sample) int { return a.time.Compare(b.time) }
	byValue := func(a, b sample) int { return cmp.Compare(a.value, b.value) }
	var sb strings.Builder
	fmt.Fprintf(&sb, "## BGP Metrics for %s\n\n%s to %s UTC\n\n", target.Prefix, utc(start), utc(end))
	sb.WriteString("| Prefix | Reachability at end | Lowest | Lowest at (UTC) | Path changes | Most at (UTC) |\n|---|---:|---:|---|---:|---|\n")
	var dips []string
	compared := false // any reachability with an earlier one
	prefixes := slices.Sorted(maps.Keys(byPrefix))
	for _, prefix := range prefixes {
		s := byPrefix[prefix]
		slices.SortStableFunc(s.reach, byTime)
		slices.SortStableFunc(s.changes, byTime)
		last, lowest, lowestAt, total, mostAt := "-", "-", "-", "-", "-"
		if len(s.reach) > 0 {
			last = fmt.Sprintf("%.1f%%", s.reach[len(s.reach)-1].value)
			low := slices.MinFunc(s.reach, byValue)
			lowest, lowestAt = fmt.Sprintf("%.1f%%", low.value), utc(low.time)
			for i, r := range s.reach {
				compared = compared || i > 0
				if i > 0 && r.value != s.reach[i-1].value {
					dips = append(dips, fmt.Sprintf("| %s | %s | %.1f%% | %.1f%% |", utc(r.time), prefix, s.reach[i-1].value, r.value))
				}
			}
		}
		if len(s.changes) > 0 {
			sum := 0.0
			for _, c := range s.changes {
				sum += c.value
			}
			total = fmt.Sprintf("%.0f", sum)
			if most := slices.MaxFunc(s.changes, byValue); most.value > 0 {
				mostAt = utc(most.time)
			}
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s | %s |\n", prefix, last, lowest, lowestAt, total, mostAt)
	}

	if !compared {
		sb.WriteString("\nThere is not enough data to tell if reachability changed.\n")
		return sb.String(), nil
	}
	if len(dips) == 0 {
		sb.WriteString("\nReachability did not change.\n")
		return sb.String(), nil
	}
	const maxDips = 50
	sb.WriteString("\n### Reachability changes\n\n| Time (UTC) | Prefix | From | To |\n|---|---|---:|---:|\n")
	sb.WriteString(strings.Join(dips[:min(maxDips, len(dips))], "\n") + "\n")
	if len(dips) > maxDips {
		fmt.Fprintf(&sb, "\n%d more changes are not shown.\n", len(dips)-maxDips)
	}
	return sb.String(), nil
}

type bgpRoute struct {
	NLRI         nlri     `json:"nlri"`
	Origin       uint32   `json:"originAsn"`
	ASPath       []string `json:"asPath"`
	RPKI         string   `json:"rpkiStatus"`
	VantagePoint struct {
		Collector string `json:"collector"`
		PeerIP    string `json:"peerIp"`
	} `json:"vantagePoint"`
}

// path returns the AS path without prepending.
func (r bgpRoute) path() string {
	return strings.Join(slices.Compact(slices.Clone(r.ASPath)), " ")
}

// upstream returns the ASN that the origin announces the prefix to.
func (r bgpRoute) upstream() string {
	origin := strconv.FormatUint(uint64(r.Origin), 10)
	for _, asn := range slices.Backward(r.ASPath) {
		if asn != origin {
			return asn
		}
	}
	return ""
}

// viewpoint identifies the vantage point and prefix of a route.
func (r bgpRoute) viewpoint() string {
	return r.VantagePoint.Collector + " " + r.VantagePoint.PeerIP + " " + r.NLRI.Prefix
}

func makeGetBGPRoutesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := bgpRoutes(ctx, client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

func bgpRoutes(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (string, error) {
	target, err := requestedPrefix(request)
	if err != nil {
		return "", err
	}
	at, err := optionalTime(request, "time", time.Now())
	if err != nil {
		return "", err
	}
	before, err := optionalTime(request, "compare_time", time.Time{})
	if err != nil {
		return "", err
	}
	if !before.IsZero() && !before.Before(at) {
		return "", errors.New("compare_time must be before time")
	}
	covered, err := optionalBool(request, "include_covered", false)
	if err != nil {
		return "", err
	}
	rpki, err := optionalBool(request, "check_rpki", true)
	if err != nil {
		return "", err
	}

	names := make(map[string]string) // by ASN
	get := func(t time.Time) ([]bgpRoute, error) {
		data, err := client.V6(ctx, "POST", bgpPath+"/routes", map[string]interface{}{
			"time":           t.UTC().Format(time.RFC3339),
			"target":         target,
			"includeCovered": covered,
			"checkRpki":      rpki,
		})
		if err != nil {
			return nil, fmt.Errorf("failed to get BGP routes: %w", err)
		}
		var resp struct {
			Routes  []bgpRoute        `json:"routes"`
			ASNames map[string]string `json:"asNames"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, fmt.Errorf("failed to parse BGP routes: %w", err)
		}
		maps.Copy(names, resp.ASNames)
		return resp.Routes, nil
	}
	routes, err := get(at)
	if err != nil {
		return "", err
	}
	var old []bgpRoute
	if !before.IsZero() {
		if old, err = get(before); err != nil {
			return "", err
		}
	}

	var sb strings.Builder
	utc := func(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") }
	fmt.Fprintf(&sb, "## BGP Routes to %s at %s UTC\n\n", target.Prefix, utc(at))
	if len(routes) == 0 {
		sb.WriteString("**No vantage point has a route.**\n\n")
	}

	name := func(asn string) string {
		if n := names[asn]; n != "" {
			return "AS" + asn + " " + tableCell(n)
		}
		return "AS" + asn
	}
	origin := func(r bgpRoute) string {
		s := name(strconv.FormatUint(uint64(r.Origin), 10))
		if covered {
			s = r.NLRI.Prefix + " from " + s
		}
		return s
	}
	upstream := func(r bgpRoute) string {
		if u := r.upstream(); u != "" {
			return name(u)
		}
		return "none"
	}
	path := func(r bgpRoute) string {
		if covered {
			return r.NLRI.Prefix + ": " + r.path()
		}
		return r.path()
	}
	status := func(r bgpRoute) string { return enumLabel(r.RPKI, "RPKI_STATUS_") }

	compare := !before.IsZero()
	// table counts routes by f, now and possibly before.
	table := func(title string, limit int, f func(bgpRoute) string) {
		now, then := make(map[string]int), make(map[string]int)
		for _, r := range routes {
			now[f(r)]++
		}
		for _, r := range old {
			then[f(r)]++
		}
		if len(now)+len(then) == 0 {
			return
		}
		keys := maps.Clone(now)
		maps.Copy(keys, then)
		sorted := slices.SortedFunc(maps.Keys(keys), func(a, b string) int {
			return cmp.Or(cmp.Compare(now[b]+then[b], now[a]+then[a]), cmp.Compare(a, b))
		})
		fmt.Fprintf(&sb, "### %s\n\n| %s | Routes |", title, title)
		if compare {
			sb.WriteString(" Before |")
		}
		sb.WriteString("\n|---|---:|")
		if compare {
			sb.WriteString("---:|")
		}
		sb.WriteString("\n")
		for _, k := range sorted[:min(limit, len(sorted))] {
			fmt.Fprintf(&sb, "| %s | %d |", k, now[k])
			if compare {
				fmt.Fprintf(&sb, " %d |", then[k])
			}
			sb.WriteString("\n")
		}
		if len(sorted) > limit {
			fmt.Fprintf(&sb, "\n%d more are not shown.\n", len(sorted)-limit)
		}
		sb.WriteString("\n")
	}

	if compare {
		writeBGPChanges(&sb, utc(before), old, routes)
	}
	table("Origin", 20, origin)
	if rpki {
		table("RPKI status", 20, status)
	}
	table("Upstream", 20, upstream)
	table("AS path", 15, path)
	return sb.String(), nil
}

// writeBGPChanges summarizes how routes differ from old.
func writeBGPChanges(sb *strings.Builder, oldTime string, old, routes []bgpRoute) {
	// A viewpoint may have several routes, in any order.
	type routeSet struct{ origins, paths map[string]bool }
	group := func(routes []bgpRoute) map[string]routeSet {
		sets := make(map[string]routeSet)
		for _, r := range routes {
			v := r.viewpoint()
			if _, ok := sets[v]; !ok {
				sets[v] = routeSet{make(map[string]bool), make(map[string]bool)}
			}
			sets[v].origins[strconv.FormatUint(uint64(r.Origin), 10)] = true
			sets[v].paths[r.path()] = true
		}
		return sets
	}
	then, now := group(old), group(routes)
	var origins, paths, gained, lost int
	for v, r := range now {
		o, ok := then[v]
		if !ok {
			gained++
			continue
		}
		if !maps.Equal(o.origins, r.origins) {
			origins++
		}
		if !maps.Equal(o.paths, r.paths) {
			paths++
		}
	}
	for v := range then {
		if _, ok := now[v]; !ok {
			lost++
		}
	}
	fmt.Fprintf(sb, "### Changes since %s UTC\n\n", oldTime)
	if origins+paths+gained+lost == 0 {
		sb.WriteString("None.\n\n")
		return
	}
	fmt.Fprintf(sb, "- Origin changed: %d routes\n- Path changed: %d routes\n- New routes: %d\n- Lost routes: %d\n\n", origins, paths, gained, lost)
}
