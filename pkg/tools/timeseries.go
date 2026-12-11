package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerTimeSeriesTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_query_timeseries",
		mcp.WithDescription("Query traffic over time, to see when a spike or drop started, and how long it lasted. Returns a table with a row per time and a column per series, plus the average and peak of each series. Times are in UTC."),
		mcp.WithString("dimension",
			mcp.Description("Group-by dimension(s), comma-separated, e.g. AS_dst or InterfaceID_src. Default: Traffic (a single series for the total)"),
		),
		mcp.WithString("metric",
			mcp.Description("bytes (default), in_bytes, out_bytes, packets, in_packets or out_packets"),
		),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Look-back time in seconds. Default: 3600. Ignored if starting_time is set."),
		),
		mcp.WithString("starting_time",
			mcp.Description("Start time in UTC, as 'YYYY-MM-DD HH:mm:00'."),
		),
		mcp.WithString("ending_time",
			mcp.Description("End time in UTC, as 'YYYY-MM-DD HH:mm:00'. Needs starting_time. Default: 5 minutes ago, as the newest data may be incomplete."),
		),
		mcp.WithNumber("topx",
			mcp.Description("Number of series (1-10). Default: 5"),
		),
		mcp.WithNumber("max_points",
			mcp.Description("Number of times to show at most (2-500). Data in between is averaged. Default: 60"),
		),
		withQueryFilters(),
	), makeQueryTimeSeriesHandler(client))
}

func makeQueryTimeSeriesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		text, err := queryTimeSeries(ctx, client, request, devices)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	})
}

type point struct {
	time  int64 // in ms
	value float64
}

type series struct {
	name   string
	row    flowRow
	points []point
}

// peak returns the point with the highest value.
func (s series) peak() point {
	return slices.MaxFunc(s.points, func(a, b point) int { return cmp.Compare(a.value, b.value) })
}

// timeSeries returns the time series of a row in order, as
//
//	"timeSeries": {"both_bits_per_sec": {"flow": [[time in ms, value, interval in s], ...]}}
func (r flowRow) timeSeries() (points []point, interval int64) {
	outer, _ := r["timeSeries"].(map[string]interface{})
	for _, v := range outer {
		inner, _ := v.(map[string]interface{})
		tuples, _ := inner["flow"].([]interface{})
		for _, t := range tuples {
			tuple, _ := t.([]interface{})
			if len(tuple) < 2 {
				continue
			}
			ts, ok1 := tuple[0].(float64)
			value, ok2 := tuple[1].(float64)
			if !ok1 || !ok2 {
				continue
			}
			if len(tuple) > 2 {
				if i, ok := tuple[2].(float64); ok {
					interval = int64(i)
				}
			}
			points = append(points, point{int64(ts), value})
		}
		if len(points) > 0 {
			break // there is only one, as the query has one raw aggregate
		}
	}
	slices.SortFunc(points, func(a, b point) int { return cmp.Compare(a.time, b.time) })
	return points, interval
}

func queryTimeSeries(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest, devices string) (string, error) {
	dimensions, err := requestedDimensions(request, "Traffic")
	if err != nil {
		return "", err
	}
	metric, err := optionalChoice(request, "metric", "bytes", "in_bytes", "out_bytes", "packets", "in_packets", "out_packets")
	if err != nil {
		return "", err
	}
	topx, err := optionalInt(request, "topx", 5, 1, 10)
	if err != nil {
		return "", err
	}
	maxPoints, err := optionalInt(request, "max_points", 60, 2, 500)
	if err != nil {
		return "", err
	}
	start, err := optionalQueryTime(request, "starting_time")
	if err != nil {
		return "", err
	}
	end, err := optionalQueryTime(request, "ending_time")
	if err != nil {
		return "", err
	}

	query, err := flowQuery(request, devices, metric, dimensions, topx)
	if err != nil {
		return "", err
	}
	switch {
	case start.IsZero() && !end.IsZero():
		return "", errors.New("ending_time needs starting_time")
	case end.IsZero():
		end = time.Now().UTC().Add(-ingestDelay).Truncate(time.Minute)
	}
	if start.IsZero() {
		lookback, err := optionalInt(request, "lookback_seconds", 3600, 60, 366*86400)
		if err != nil {
			return "", err
		}
		start = end.Add(-time.Duration(lookback) * time.Second)
	}
	if !start.Before(end) {
		return "", fmt.Errorf("starting_time must be before %s", end.Format(queryTimeFormat))
	}
	setWindow(query, start, end)

	// The result has time series only if an aggregate is raw.
	m := flowMetrics[metric]
	query["aggregates"] = []map[string]interface{}{
		{"name": "avg_" + m.rate, "column": m.column, "fn": "average", "sample_rate": 1},
		{"name": "max_" + m.rate, "column": m.column, "fn": "max", "sample_rate": 1, "raw": true},
	}

	rows, err := topX(ctx, client, query)
	if err != nil {
		return "", fmt.Errorf("query failed: %w", err)
	}
	if len(rows) == 0 {
		return "No traffic matches the query.", nil
	}
	var all []series
	var interval int64 // in s
	for _, r := range rows {
		points, i := r.timeSeries()
		if len(points) == 0 {
			continue // not in the topx
		}
		interval = max(interval, i)
		all = append(all, series{r.key(), r, points})
		if len(all) == topx {
			break
		}
	}
	if len(all) == 0 {
		return "", errors.New("Kentik returned totals, but no time series")
	}
	return formatTimeSeries(all, metric, interval, maxPoints), nil
}

func formatTimeSeries(all []series, metric string, interval int64, maxPoints int) string {
	first, last := int64(math.MaxInt64), int64(math.MinInt64)
	for _, s := range all {
		first = min(first, s.points[0].time)
		last = max(last, s.points[len(s.points)-1].time)
	}
	// Show a multiple of the interval, for at most maxPoints buckets.
	unit := max(interval, 1) * 1000
	count := (last-first)/unit + 1
	perBucket := (count + int64(maxPoints) - 1) / int64(maxPoints)
	step := unit * perBucket

	utc := func(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02 15:04:05") }
	rate := flowMetrics[metric].rate

	var sb strings.Builder
	fmt.Fprintf(&sb, "## Time Series (%s)\n\n| # | Series | Avg | Peak | Peak time (UTC) |\n|---|---|---:|---:|---|\n", metric)
	for i, s := range all {
		peak := s.peak()
		fmt.Fprintf(&sb, "| %d | %s | %s | %s | %s |\n", i+1, truncate(s.name, 90),
			formatRate(s.row.float("avg_"+rate), metric), formatRate(peak.value, metric), utc(peak.time))
	}

	if perBucket > 1 {
		fmt.Fprintf(&sb, "\nEach value is the average of %s.", time.Duration(step)*time.Millisecond)
	}
	sb.WriteString("\n\n| Time (UTC) |")
	for i := range all {
		fmt.Fprintf(&sb, " %d |", i+1)
	}
	sb.WriteString("\n|---|" + strings.Repeat("---:|", len(all)) + "\n")

	type bucket struct{ sum, n float64 }
	table := make(map[int64][]bucket)
	for i, s := range all {
		for _, p := range s.points {
			t := first + (p.time-first)/step*step
			if table[t] == nil {
				table[t] = make([]bucket, len(all))
			}
			table[t][i].sum += p.value
			table[t][i].n++
		}
	}
	for t := first; t <= last; t += step {
		buckets, ok := table[t]
		if !ok {
			continue
		}
		fmt.Fprintf(&sb, "| %s |", utc(t))
		for _, b := range buckets {
			if b.n == 0 {
				sb.WriteString(" - |")
				continue
			}
			// Intervals without flows have no point. The last bucket may be
			// shorter.
			n := min(perBucket, (last-t)/unit+1)
			fmt.Fprintf(&sb, " %s |", formatRate(b.sum/max(b.n, float64(n)), metric))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}
