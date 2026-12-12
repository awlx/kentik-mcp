package tools

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerChangeTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_query_changes",
		mcp.WithDescription("Find what changed: compare traffic in one time window with an earlier one, e.g. the last hour with the same hour a week ago. Shows the total change and the keys (ASNs, interfaces, ports, ...) that changed the most. Useful for explaining traffic spikes and drops. To compare bytes with flows instead, use kentik_query_compare."),
		mcp.WithString("dimension", mcp.Required(),
			mcp.Description("Group-by dimension(s), comma-separated. E.g. AS_src, AS_dst, Port_dst, InterfaceID_src, i_device_site_name"),
		),
		mcp.WithString("metric",
			mcp.Description("bytes (default), in_bytes, out_bytes, packets, in_packets, out_packets or fps"),
		),
		mcp.WithNumber("window_seconds",
			mcp.Description("Length of both time windows, in seconds. Default: 3600"),
		),
		mcp.WithString("ending_time",
			mcp.Description("End of the current window in UTC, as 'YYYY-MM-DD HH:mm:00'. Default: 5 minutes ago, as the newest data may be incomplete."),
		),
		mcp.WithNumber("offset_seconds",
			mcp.Description("How much earlier the baseline window is, in seconds. E.g. 86400 for a day earlier. At least window_seconds. Default: 604800 (a week)"),
		),
		mcp.WithNumber("limit",
			mcp.Description("Number of changes to show. Default: 20"),
		),
		withQueryFilters(),
	), makeQueryChangesHandler(client))
}

func makeQueryChangesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		text, err := queryChanges(ctx, client, request, devices)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	})
}

func queryChanges(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest, devices string) (string, error) {
	const year = 366 * 86400
	dimensions, err := requestedDimensions(request, "")
	if err != nil {
		return "", err
	}
	metric, err := optionalChoice(request, "metric", "bytes", "in_bytes", "out_bytes", "packets", "in_packets", "out_packets", "fps")
	if err != nil {
		return "", err
	}
	window, err := optionalInt(request, "window_seconds", 3600, 60, 31*86400)
	if err != nil {
		return "", err
	}
	// Queries are to the minute.
	window -= window % 60
	offset, err := optionalInt(request, "offset_seconds", max(7*86400, window), window, year)
	if err != nil {
		return "", err
	}
	offset -= offset % 60
	limit, err := optionalInt(request, "limit", 20, 1, 2*maxDepth)
	if err != nil {
		return "", err
	}
	end, err := optionalQueryTime(request, "ending_time")
	if err != nil {
		return "", err
	}
	if end.IsZero() {
		end = time.Now().Add(-ingestDelay).Truncate(time.Minute)
	} else if end.After(time.Now()) {
		return "", fmt.Errorf("ending_time is in the future")
	}

	avg := "avg_" + flowMetrics[metric].rate
	get := func(end time.Time) (*trafficPeriod, error) {
		p := &trafficPeriod{start: end.Add(-time.Duration(window) * time.Second), end: end}
		// The rows do not include all traffic, so query the total as well.
		for i, dims := range [][]string{dimensions, {"Traffic"}} {
			query, err := flowQuery(request, devices, metric, dims, maxDepth)
			if err != nil {
				return nil, err
			}
			setWindow(query, p.start, p.end)
			rows, err := topX(ctx, client, query)
			if err != nil {
				return nil, fmt.Errorf("query failed: %w", err)
			}
			if i == 1 {
				for _, r := range rows {
					p.total += r.float(avg)
				}
				continue
			}
			p.setRows(rows, avg)
		}
		return p, nil
	}
	current, err := get(end)
	if err != nil {
		return "", err
	}
	baseline, err := get(end.Add(-time.Duration(offset) * time.Second))
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	const minutes = "2006-01-02 15:04"
	fmt.Fprintf(&sb, "## What Changed by %s (%s)\n\n", strings.Join(dimensions, ", "), metric)
	fmt.Fprintf(&sb, "- Current: %s to %s UTC, avg %s\n", current.start.UTC().Format(minutes), current.end.UTC().Format(minutes), formatRate(current.total, metric))
	fmt.Fprintf(&sb, "- Baseline: %s to %s UTC, avg %s\n", baseline.start.UTC().Format(minutes), baseline.end.UTC().Format(minutes), formatRate(baseline.total, metric))
	fmt.Fprintf(&sb, "- **Total change: %s (%s)**\n\n", formatChange(current.total-baseline.total, metric), formatPercentChange(current.total, baseline.total))
	if len(current.values)+len(baseline.values) == 0 {
		sb.WriteString("No traffic in either window.\n")
		return sb.String(), nil
	}
	if len(current.values) == 0 || len(baseline.values) == 0 {
		sb.WriteString("**One of the windows has no data, so this may not be a real change.**\n\n")
	}
	writeTrafficChanges(&sb, current, baseline, metric, limit)
	return sb.String(), nil
}

// trafficPeriod is the traffic in a time window by key.
type trafficPeriod struct {
	start, end time.Time
	total      float64
	values     map[string]float64
	full       bool // if there may be more keys than in values
}

// setRows sets the values from the rows of a query with maxDepth.
func (p *trafficPeriod) setRows(rows []flowRow, aggregate string) {
	p.full = len(rows) >= maxDepth
	p.values = make(map[string]float64)
	for _, r := range rows {
		p.values[r.key()] += r.float(aggregate)
	}
}

type trafficChange struct {
	key       string
	now, then float64
	note      string
}

// trafficChanges returns the changes of all keys, largest first. It is
// partial if the traffic of some keys is only known in one of the periods.
func trafficChanges(current, baseline *trafficPeriod) (changes []trafficChange, partial bool) {
	for key, v := range current.values {
		c := trafficChange{key: key, now: v}
		then, ok := baseline.values[key]
		c.then = then
		switch {
		case ok:
		case baseline.full:
			c.note, partial = "not in baseline top", true
		default:
			c.note = "new"
		}
		changes = append(changes, c)
	}
	for key, v := range baseline.values {
		if _, ok := current.values[key]; ok {
			continue
		}
		c := trafficChange{key: key, then: v, note: "gone"}
		if current.full {
			c.note, partial = "not in current top", true
		}
		changes = append(changes, c)
	}
	slices.SortFunc(changes, func(a, b trafficChange) int {
		da, db := math.Abs(a.now-a.then), math.Abs(b.now-b.then)
		switch {
		case da > db:
			return -1
		case da < db:
			return 1
		}
		return strings.Compare(a.key, b.key)
	})
	return changes, partial
}

// writeTrafficChanges writes a table of the largest changes.
func writeTrafficChanges(sb *strings.Builder, current, baseline *trafficPeriod, metric string, limit int) {
	changes, partial := trafficChanges(current, baseline)
	sb.WriteString("| Key | Baseline | Current | Change | % | Note |\n|---|---:|---:|---:|---:|---|\n")
	for _, c := range changes[:min(limit, len(changes))] {
		then, now := formatRate(c.then, metric), formatRate(c.now, metric)
		percent := formatPercentChange(c.now, c.then)
		switch c.note {
		case "not in baseline top":
			then, percent = "?", "?"
		case "not in current top":
			now, percent = "?", "?"
		}
		fmt.Fprintf(sb, "| %s | %s | %s | %s | %s | %s |\n", truncate(c.key, 90), then, now,
			formatChange(c.now-c.then, metric), percent, c.note)
	}
	if len(changes) > limit {
		fmt.Fprintf(sb, "\n%d smaller changes are not shown.\n", len(changes)-limit)
	}
	if partial {
		fmt.Fprintf(sb, "\nOnly the top %d keys of each window are known. Changes of keys that are in one of them only (?) are upper bounds.\n", maxDepth)
	}
}

func formatChange(v float64, metric string) string {
	if v < 0 {
		return "-" + formatRate(-v, metric)
	}
	return "+" + formatRate(v, metric)
}

func formatPercentChange(now, then float64) string {
	if then == 0 {
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", (now-then)/then*100)
}
