package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerAlertDrilldownTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_investigate_alert",
		mcp.WithDescription("Show the traffic behind an alert: what the alert is, its traffic over time, starting before the alert did, and what changed compared to an earlier time. Only traffic of flow alerts is queried, using up to 5 flow queries; other alerts are just described. All times are in UTC."),
		mcp.WithString("alert_id", mcp.Required(),
			mcp.Description("ID of the alert, as shown by kentik_list_alerts"),
		),
		mcp.WithString("dimensions",
			mcp.Description("One or two dimensions to break changes down by, comma-separated and each on its own. E.g. AS_src,Port_dst. Default: depends on the alert"),
		),
		mcp.WithString("metric",
			mcp.Description("bytes, in_bytes, out_bytes, packets, in_packets or out_packets. Default: that of the alert"),
		),
		mcp.WithNumber("lead_in_minutes",
			mcp.Description("How much of the time before and after the alert to show (5-1440). Default: 30"),
		),
		mcp.WithNumber("offset_seconds",
			mcp.Description("How much earlier than the alert the baseline is, in seconds. E.g. 86400 (the minimum) for a day. Default: 604800 (a week)"),
		),
	), makeInvestigateAlertHandler(client))
}

func makeInvestigateAlertHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := investigateAlert(ctx, client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

const (
	// maxAlertWindow limits how much of a long alert is queried. Baselines are
	// at least that much earlier, so they do not overlap with it.
	maxAlertWindow = 24 * time.Hour

	// minAlertWindow is the time to compare for shorter alerts.
	minAlertWindow = 5 * time.Minute

	alertChangeLimit = 10 // changes to show per dimension
)

// alertDetails holds more fields of an alert than lists show.
type alertDetails struct {
	alert
	HighestSeverity  string `json:"highestSeverity"`
	EndTimeAt        string `json:"endTimeAt"`
	EventStartTimeAt string `json:"eventStartTimeAt"`
}

// flowValue holds what a flow alert measured. Values may also be strings such
// as "NaN".
type flowValue struct {
	MetricValues []struct {
		Name  string      `json:"name"`
		Value interface{} `json:"value"`
	} `json:"metricValues"`
	ActivationStatus string      `json:"activationStatus"`
	BaselineValue    interface{} `json:"baselineValue"`
}

type nmsMetrics map[string]struct {
	Metrics map[string]interface{} `json:"metrics"`
}

// parsedAlert is an alert with all that is shown of it.
type parsedAlert struct {
	alertDetails
	flow              flowValue
	metrics, previous nmsMetrics
}

func getAlert(ctx context.Context, client *kentik.Client, id string) (*parsedAlert, error) {
	data, err := client.V6(ctx, "GET", "/v202505/alerts/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get alert: %w", err)
	}
	var resp struct {
		Alert json.RawMessage `json:"alert"`
	}
	var a parsedAlert
	var contexts struct {
		Flow flowValue `json:"flow"`
		NMS  struct {
			Metrics  nmsMetrics `json:"metricValues"`
			Previous nmsMetrics `json:"previousMetricValues"`
		} `json:"nms"`
	}
	err = json.Unmarshal(data, &resp)
	if err == nil && len(resp.Alert) == 0 {
		err = errors.New("no alert in response")
	}
	if err == nil {
		err = json.Unmarshal(resp.Alert, &a.alertDetails)
	}
	if err == nil {
		err = json.Unmarshal(resp.Alert, &contexts)
	}
	if err == nil && a.ID == "" {
		err = errors.New("the alert has no ID")
	}
	if err != nil {
		return nil, fmt.Errorf("unexpected response for alert: %w", err)
	}
	a.flow, a.metrics, a.previous = contexts.Flow, contexts.NMS.Metrics, contexts.NMS.Previous
	return &a, nil
}

// aboutFlows reports whether the alert is about flows.
func (a *parsedAlert) aboutFlows() bool {
	switch a.Source.PolicyType {
	case "POLICY_TYPE_TRAFFIC", "POLICY_TYPE_PROTECT", "POLICY_TYPE_CLOUD":
		return true
	case "", "POLICY_TYPE_UNSPECIFIED", "POLICY_TYPE_INVALID_MAPPING": // e.g. a deleted policy
		return len(a.Flow.Keys) > 0 || len(a.flow.MetricValues) > 0
	}
	return false
}

// alertPolicy holds the fields of an alert policy that are shown.
type alertPolicy struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Flow        struct {
		Dataset struct {
			Dimensions []string     `json:"dimensions"`
			Metrics    []string     `json:"metrics"`
			Filters    policyFilter `json:"filters"`
			Sources    struct {
				AllDevices bool     `json:"allDevices"`
				DeviceIDs  []string `json:"deviceIds"`
				LabelIDs   []string `json:"labelIds"`
				SiteIDs    []string `json:"siteIds"`
				Types      []string `json:"types"`
			} `json:"sources"`
		} `json:"dataset"`
	} `json:"flow"`
	Levels []struct {
		Severity string `json:"severity"`
		Flow     struct {
			Conditions []struct {
				Static struct {
					Metric string `json:"metric"`
				} `json:"static"`
				Ratio struct {
					LHSMetric string `json:"lhsMetric"`
					RHSMetric string `json:"rhsMetric"`
				} `json:"ratio"`
			} `json:"conditions"`
		} `json:"flow"`
	} `json:"levels"`
}

// conditionMetrics returns the metrics in the conditions for a severity.
// Other types of conditions do not name any.
func (p *alertPolicy) conditionMetrics(severity string) (metrics []string) {
	for _, l := range p.Levels {
		if l.Severity != severity {
			continue
		}
		for _, c := range l.Flow.Conditions {
			for _, m := range []string{c.Static.Metric, c.Ratio.LHSMetric, c.Ratio.RHSMetric} {
				if m != "" {
					metrics = append(metrics, m)
				}
			}
		}
	}
	return metrics
}

type policyFilter struct {
	Not       bool   `json:"not"`
	Connector string `json:"connector"`
	Filters   []struct {
		Field    string `json:"field"`
		Operator string `json:"operator"`
		Value    string `json:"value"`
	} `json:"filters"`
	Groups []policyFilter `json:"groups"`
	Saved  []struct {
		ID  string `json:"id"`
		Not bool   `json:"not"`
	} `json:"saved"`
}

// String describes the filter. It is empty if it does not limit anything.
func (f policyFilter) String() string {
	var parts []string
	for _, x := range f.Filters {
		op := strings.ReplaceAll(enumLabel(x.Operator, "OPERATOR_"), "_", " ")
		parts = append(parts, strings.TrimSpace(x.Field+" "+op+" "+x.Value))
	}
	for _, g := range f.Groups {
		if s := g.String(); s != "" {
			parts = append(parts, "("+s+")")
		}
	}
	for _, s := range f.Saved {
		not := ""
		if s.Not {
			not = "not "
		}
		parts = append(parts, not+"saved filter "+s.ID)
	}
	connector := " and "
	if f.Connector == "FILTER_CONNECTOR_OR" {
		connector = " or "
	}
	s := strings.Join(parts, connector)
	if f.Not && s != "" {
		s = "not (" + s + ")"
	}
	return s
}

// getAlertPolicy gets the policy of an alert. It is nil if Kentik does not
// have it.
func getAlertPolicy(ctx context.Context, client *kentik.Client, source alertSource) (*alertPolicy, error) {
	switch source.PolicyType {
	case "", "POLICY_TYPE_UNSPECIFIED", "POLICY_TYPE_INVALID_MAPPING":
		return nil, nil
	}
	if source.ID == "" {
		return nil, nil
	}
	data, err := client.V6(ctx, "POST", "/v202505/policies/list", map[string]interface{}{
		"pagination": map[string]int{"limit": 1},
		"filters":    map[string]interface{}{"sources": []alertSource{source}},
	})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Policies []struct {
			Source alertSource `json:"source"`
			alertPolicy
		} `json:"policies"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse policy: %w", err)
	}
	for _, p := range resp.Policies {
		if p.Source == source {
			return &p.alertPolicy, nil
		}
	}
	return nil, nil
}

// flowFilter is a filter of a flow query.
type flowFilter struct{ field, operator, value string }

// keyNumber matches values that are a number, such as "443" or the AS number
// in "Example (64500)".
var keyNumber = regexp.MustCompile(`^(\d+)$|\((\d+)\)$`)

// keyCountry matches values that are a country code or end with one.
var keyCountry = regexp.MustCompile(`^([A-Z]{2})$|\(([A-Z]{2})\)$`)

// numberFields are the filters of dimensions with numeric values.
var numberFields = map[string]string{
	"AS_src": "src_as", "AS_dst": "dst_as",
	"Port_src": "l4_src_port", "Port_dst": "l4_dst_port",
	"Proto": "protocol",
}

// filters returns the flow filters for the key of a dimension. It returns
// none if it does not know how to filter for it.
func (k alertKey) filters(dimension string, all map[string]alertKey) []flowFilter {
	value := strings.TrimSpace(k.ExtendedValue)
	match := func(re *regexp.Regexp) string {
		m := re.FindStringSubmatch(value)
		if m == nil {
			return ""
		}
		return cmp.Or(m[1], m[2])
	}
	one := func(field, operator, value string) []flowFilter {
		if value == "" {
			return nil
		}
		return []flowFilter{{field, operator, value}}
	}

	// Such as IP_dst or IP_dst_cidr_24_48.
	for prefix, field := range map[string]string{"IP_src": "inet_src_addr", "IP_dst": "inet_dst_addr"} {
		if dimension == prefix {
			if a, err := netip.ParseAddr(value); err == nil && a.Zone() == "" {
				return one(field, "ILIKE", value)
			}
			return nil
		}
		if strings.HasPrefix(dimension, prefix+"_cidr") {
			if p, err := netip.ParsePrefix(value); err == nil && p.Bits() > 0 {
				return one(field, "ILIKE", value)
			}
			return nil
		}
	}
	if field, ok := numberFields[dimension]; ok {
		return one(field, "=", match(keyNumber))
	}
	switch dimension {
	case "Geography_src":
		return one("src_geo", "=", match(keyCountry))
	case "Geography_dst":
		return one("dst_geo", "=", match(keyCountry))
	case "i_src_connect_type_name", "i_dst_connect_type_name":
		return one(dimension, "=", value)
	case "i_device_site_name":
		return one(dimension, "=", cmp.Or(k.Site.Name, value))
	case "i_device_id":
		return one(dimension, "=", cmp.Or(k.Device.ID, match(keyNumber)))
	case "InterfaceID_src", "InterfaceID_dst":
		// SNMP IDs are not unique without the device.
		device := k.Device.ID
		if fs := all["i_device_id"].filters("i_device_id", nil); device == "" && len(fs) > 0 {
			device = fs[0].value
		}
		if device == "" || k.Interface.SNMPID == "" {
			return nil
		}
		port := "input_port" // InterfaceID_src is the ingress interface
		if dimension == "InterfaceID_dst" {
			port = "output_port"
		}
		return []flowFilter{{port, "=", k.Interface.SNMPID}, {"i_device_id", "=", device}}
	}
	return nil
}

// alertFilters returns the flow filters for what the alert fired on, and the
// dimensions that it could not map to filters.
func alertFilters(a *parsedAlert, policy *alertPolicy) (filters []flowFilter, unmapped []string) {
	var dimensions []string
	for d := range a.Flow.Keys {
		dimensions = append(dimensions, d)
	}
	if policy != nil {
		for _, d := range policy.Flow.Dataset.Dimensions {
			if _, ok := a.Flow.Keys[d]; !ok {
				dimensions = append(dimensions, d) // no value is known
			}
		}
	}
	slices.Sort(dimensions)
	for _, d := range slices.Compact(dimensions) {
		if d == "Traffic" { // everything
			continue
		}
		fs := a.Flow.Keys[d].filters(d, a.Flow.Keys)
		if len(fs) == 0 {
			unmapped = append(unmapped, d)
		}
		for _, f := range fs {
			if !slices.Contains(filters, f) {
				filters = append(filters, f)
			}
		}
	}
	return filters, unmapped
}

// alertMetrics maps names of metrics in alerts to those of flow queries.
var alertMetrics = map[string]string{
	"bits": "bytes", "bytes": "bytes", "packets": "packets",
	"in_bits": "in_bytes", "in_bytes": "in_bytes", "bits_in": "in_bytes", "bytes_in": "in_bytes",
	"out_bits": "out_bytes", "out_bytes": "out_bytes", "bits_out": "out_bytes", "bytes_out": "out_bytes",
	"in_packets": "in_packets", "packets_in": "in_packets",
	"out_packets": "out_packets", "packets_out": "out_packets",
}

// flowMetric returns the metric to query for the alert, and where it is from.
func (a *parsedAlert) flowMetric(policy *alertPolicy) (metric, note string) {
	type candidate struct{ name, source string }
	var candidates []candidate
	if policy != nil {
		metrics := policy.conditionMetrics(a.Severity)
		if len(metrics) == 0 { // such as if the severity is clear by now
			metrics = policy.conditionMetrics(a.HighestSeverity)
		}
		for _, m := range metrics {
			candidates = append(candidates, candidate{m, "from the condition of the policy"})
		}
		for _, m := range policy.Flow.Dataset.Metrics {
			candidates = append(candidates, candidate{m, "from the metrics of the policy"})
		}
	}
	for _, m := range a.flow.MetricValues {
		candidates = append(candidates, candidate{m.Name, "from the metrics of the alert"})
	}
	metric, note = "bytes", "as the metric of the alert is unknown"
	for _, c := range candidates {
		if m, ok := alertMetrics[c.name]; ok {
			metric, note = m, c.source
			break
		}
	}
	if len(candidates) > 0 {
		if main := candidates[0].name; alertMetrics[main] == "" {
			note = fmt.Sprintf("**the alert's metric %s cannot be queried over time, so this shows another**", tableCell(main))
		}
	}
	return metric, note
}

// alertDimensions returns the dimensions to break the traffic down by, given
// those that the alert fired on.
func alertDimensions(keys map[string]alertKey) []string {
	src, dst := false, false
	for k := range keys {
		src = src || strings.HasPrefix(k, "IP_src") || strings.HasPrefix(k, "AS_src")
		dst = dst || strings.HasPrefix(k, "IP_dst") || strings.HasPrefix(k, "AS_dst")
	}
	candidates := []string{"AS_src", "AS_dst", "Port_dst"}
	switch {
	case src && dst:
		candidates = []string{"Port_dst", "InterfaceID_src", "Proto"}
	case dst: // e.g. an attack
		candidates = []string{"AS_src", "Port_dst", "InterfaceID_src"}
	case src:
		candidates = []string{"AS_dst", "Port_dst", "InterfaceID_src"}
	}
	for _, d := range []string{"Port_dst", "Port_src", "Geography_src", "i_device_id"} {
		if !slices.Contains(candidates, d) {
			candidates = append(candidates, d)
		}
	}
	_, in := keys["InterfaceID_src"]
	_, out := keys["InterfaceID_dst"]
	if in || out { // which are of one device
		candidates = slices.DeleteFunc(candidates, func(d string) bool { return d == "i_device_id" })
	}
	candidates = slices.DeleteFunc(candidates, func(d string) bool {
		_, ok := keys[d]
		return ok
	})
	return candidates[:min(2, len(candidates))]
}

// parseAlertTime parses a time of an alert. It is zero if not set.
func parseAlertTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil || t.Unix() <= 0 {
		return time.Time{}
	}
	return t.UTC()
}

// alertWindow is the time of an alert to query, to the minute.
type alertWindow struct {
	start, end           time.Time // of the alert; end is not after start if it is too new
	alertStart           time.Time // before start for long alerts
	chartStart, chartEnd time.Time
	notes                []string
}

// window returns the time to query. It fails if the alert has no usable start.
func (a *parsedAlert) window(now time.Time, lead time.Duration) (*alertWindow, error) {
	// Traffic changes before it has been long enough to raise an alert.
	activated, first := parseAlertTime(a.StartTimeAt), parseAlertTime(a.EventStartTimeAt)
	if activated.IsZero() {
		activated = first
	}
	if activated.IsZero() {
		return nil, errors.New("the alert has no start time")
	}
	if first.IsZero() || first.After(activated) {
		first = activated
	}
	newest := now.UTC().Add(-ingestDelay).Truncate(time.Minute)
	first, activated = first.Truncate(time.Minute), activated.Truncate(time.Minute)
	w := &alertWindow{start: first, alertStart: first}

	active := a.State == "ALERT_STATE_ACTIVE"
	w.end = parseAlertTime(a.EndTimeAt)
	switch {
	case active:
		w.end = newest
	case w.end.IsZero():
		w.end = activated.Add(time.Hour)
		w.notes = append(w.notes, "The end of the alert is unknown, so this assumes an hour.")
	default:
		w.end = w.end.Add(time.Minute - 1).Truncate(time.Minute)
	}
	if w.end.Sub(w.start) < minAlertWindow {
		w.end = w.start.Add(minAlertWindow)
	}
	if w.end.After(newest) {
		w.end = newest
	}
	if w.end.Sub(w.start) > maxAlertWindow {
		// Cover the present, or otherwise when the alert activated.
		w.start = w.end.Add(-maxAlertWindow)
		if !active && activated.Before(w.start) {
			w.start = activated
			w.end = w.start.Add(maxAlertWindow)
		}
		w.notes = append(w.notes, fmt.Sprintf("The alert is longer than a day (from %s), so this only covers 24 hours of it, from %s to %s UTC.",
			first.Format(queryTimeFormat), w.start.Format(queryTimeFormat), w.end.Format(queryTimeFormat)))
	}
	w.chartStart, w.chartEnd = w.start.Add(-lead), w.end.Add(lead)
	if w.chartEnd.After(newest) {
		w.chartEnd = newest
	}
	if !w.chartStart.Before(w.chartEnd) {
		return nil, errors.New("the alert is too new, as flows take a few minutes to show up")
	}
	return w, nil
}

func investigateAlert(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (string, error) {
	id, err := requireID(request, "alert_id")
	if err != nil {
		return "", err
	}
	lead, err := optionalInt(request, "lead_in_minutes", 30, 5, 1440)
	if err != nil {
		return "", err
	}
	offset, err := optionalInt(request, "offset_seconds", 7*86400, 86400, 366*86400)
	if err != nil {
		return "", err
	}
	offset -= offset % 60 // queries are to the minute
	metric, err := optionalChoice(request, "metric", "auto", "bytes", "in_bytes", "out_bytes", "packets", "in_packets", "out_packets")
	if err != nil {
		return "", err
	}
	s, err := optionalString(request, "dimensions")
	if err != nil {
		return "", err
	}
	var dimensions []string
	for _, d := range strings.Split(s, ",") {
		if d = strings.TrimSpace(d); d != "" && !slices.Contains(dimensions, d) {
			dimensions = append(dimensions, d)
		}
	}
	if len(dimensions) > 2 {
		return "", errors.New("at most two dimensions are supported")
	}

	a, err := getAlert(ctx, client, id)
	if err != nil {
		return "", err
	}
	policy, policyErr := getAlertPolicy(ctx, client, a.Source)
	var sb strings.Builder
	writeAlert(&sb, a, policy, policyErr)
	if !a.aboutFlows() {
		writeNonFlowAlert(&sb, a)
		return sb.String(), nil
	}

	filters, unmapped := alertFilters(a, policy)
	writeAlertKeys(&sb, a, unmapped)
	sb.WriteString("\n## Traffic\n\n")
	fail := func(reason string) (string, error) {
		fmt.Fprintf(&sb, "**The traffic was not queried: %s.** Use kentik_query_timeseries and kentik_query_changes with suitable filters instead.\n", reason)
		return sb.String(), nil
	}
	if len(filters) == 0 {
		// It must be about all traffic, or this would be unrelated traffic.
		if len(unmapped) > 0 {
			return fail("none of the dimensions of the alert can be used as a filter, so it would be unrelated traffic")
		}
		_, total := a.Flow.Keys["Traffic"]
		if !total && (policy == nil || len(policy.Flow.Dataset.Dimensions) == 0) {
			return fail("Kentik does not say which traffic the alert is about")
		}
		if policy == nil {
			return fail("the alert is about all traffic that its policy looks at, but the policy is not available")
		}
		ds := policy.Flow.Dataset
		if f := ds.Filters.String(); f != "" {
			return fail("the alert is about all traffic that matches the filters of its policy, which can't be applied: " + truncate(f, 500))
		}
		if !ds.Sources.AllDevices {
			return fail("the alert is about all traffic of the devices of its policy, which may not be all devices")
		}
	}
	w, err := a.window(time.Now(), time.Duration(lead)*time.Minute)
	if err != nil {
		return fail(err.Error())
	}
	devices, warning, err := requestedDevices(ctx, client, mcp.CallToolRequest{})
	if err != nil {
		return fail(tableCell(err.Error()))
	}
	if len(dimensions) == 0 {
		dimensions = alertDimensions(a.Flow.Keys)
	}
	q := &alertQueries{client: client, devices: devices, filters: filters, window: w, metric: metric}
	metricNote := "as requested"
	if metric == "auto" {
		q.metric, metricNote = a.flowMetric(policy)
	}

	// Say what these numbers are before showing them.
	filter := "none, as the alert is about all traffic"
	if len(filters) > 0 {
		var parts []string
		for _, f := range filters {
			parts = append(parts, f.field+" "+f.operator+" "+f.value)
		}
		filter = strings.Join(parts, " and ")
	}
	fmt.Fprintf(&sb, "- Filter: %s\n- Devices: all active\n- Metric: %s (%s)\n", filter, q.metric, metricNote)
	if len(unmapped) > 0 {
		fmt.Fprintf(&sb, "- **This includes more traffic than the alert is about, as it is not filtered by: %s**\n", strings.Join(unmapped, ", "))
	}
	switch {
	case policyErr != nil || policy == nil:
		sb.WriteString("- **The policy is not available. If it has filters of its own, this includes more traffic than the alert is about.**\n")
	default:
		ds := policy.Flow.Dataset
		if f := ds.Filters.String(); f != "" {
			fmt.Fprintf(&sb, "- **The policy has filters of its own, which are not applied, so this can include more traffic than the alert is about:** %s\n", truncate(f, 500))
		}
		if src := ds.Sources; !src.AllDevices && len(src.DeviceIDs)+len(src.LabelIDs)+len(src.SiteIDs)+len(src.Types) > 0 {
			sb.WriteString("- **The policy only looks at some devices, but this includes others.**\n")
		}
	}
	for _, n := range w.notes {
		sb.WriteString("- " + n + "\n")
	}
	if warning != "" {
		sb.WriteString("- " + warning + "\n")
	}

	sb.WriteString("\n### Over Time\n\n")
	sb.WriteString(q.overTime(ctx))

	if !w.start.Before(w.end) {
		sb.WriteString("\n### What Changed\n\nThe alert is too new to compare its traffic, as flows take a few minutes to show up.\n")
	} else {
		q.writeChanges(ctx, &sb, dimensions, time.Duration(offset)*time.Second)
	}
	fmt.Fprintf(&sb, "\nThis took %d flow queries.\n", q.count)
	return sb.String(), nil
}

// alertQueries runs the flow queries for an alert.
type alertQueries struct {
	client  *kentik.Client
	devices string
	filters []flowFilter
	window  *alertWindow
	metric  string
	count   int
}

// request returns arguments as for the query tools.
func (q *alertQueries) request(args map[string]interface{}) (request mcp.CallToolRequest, err error) {
	if len(q.filters) > 0 {
		var filters []map[string]string
		for _, f := range q.filters {
			filters = append(filters, map[string]string{"filterField": f.field, "operator": f.operator, "filterValue": f.value})
		}
		data, err := json.Marshal(map[string]interface{}{
			"filterGroups": []map[string]interface{}{{"connector": "All", "filters": filters, "not": false}},
		})
		if err != nil {
			return request, err
		}
		args["filters_json"] = string(data)
	}
	request.Params.Arguments = args
	return request, nil
}

// overTime describes the total traffic around the alert.
func (q *alertQueries) overTime(ctx context.Context) string {
	request, err := q.request(map[string]interface{}{
		"metric":        q.metric,
		"starting_time": q.window.chartStart.Format(queryTimeFormat),
		"ending_time":   q.window.chartEnd.Format(queryTimeFormat),
	})
	if err != nil {
		return fmt.Sprintf("**This failed: %v**\n", err)
	}
	q.count++
	text, err := queryTimeSeries(ctx, q.client, request, q.devices)
	if err != nil {
		return fmt.Sprintf("**This failed: %v**\n", err)
	}
	return fmt.Sprintf("From %s to %s UTC:\n\n%s\n", q.window.chartStart.Format(queryTimeFormat), q.window.chartEnd.Format(queryTimeFormat),
		strings.TrimSpace(strings.TrimPrefix(text, fmt.Sprintf("## Time Series (%s)", q.metric))))
}

// traffic queries the traffic by a dimension.
func (q *alertQueries) traffic(ctx context.Context, dimension string, start, end time.Time) (*trafficPeriod, error) {
	request, err := q.request(map[string]interface{}{})
	if err != nil {
		return nil, err
	}
	query, err := flowQuery(request, q.devices, q.metric, []string{dimension}, maxDepth)
	if err != nil {
		return nil, err
	}
	setWindow(query, start, end)
	q.count++
	rows, err := topX(ctx, q.client, query)
	if err != nil {
		return nil, err
	}
	p := &trafficPeriod{start: start, end: end}
	p.setRows(rows, "avg_"+flowMetrics[q.metric].rate)
	for _, v := range p.values {
		p.total += v
	}
	return p, nil
}

// writeChanges compares the traffic during the alert with that before.
func (q *alertQueries) writeChanges(ctx context.Context, sb *strings.Builder, dimensions []string, offset time.Duration) {
	start, end := q.window.start, q.window.end
	fmt.Fprintf(sb, "\n### What Changed\n\n- Current: %s to %s UTC\n- Baseline: %s to %s UTC\n",
		start.Format(queryTimeFormat), end.Format(queryTimeFormat),
		start.Add(-offset).Format(queryTimeFormat), end.Add(-offset).Format(queryTimeFormat))
	if end.Add(-offset).After(q.window.alertStart) {
		sb.WriteString("- **The alert had already started by the time of the baseline, so the baseline is not normal traffic. Raise offset_seconds for an earlier one.**\n")
	}
	if len(dimensions) == 0 {
		sb.WriteString("\nNothing was compared, as the alert already is about all default dimensions. Choose others with the dimensions argument.\n")
	}
	for _, d := range dimensions {
		fmt.Fprintf(sb, "\n#### By %s\n\n", tableCell(d))
		current, err := q.traffic(ctx, d, start, end)
		var baseline *trafficPeriod
		if err == nil {
			baseline, err = q.traffic(ctx, d, start.Add(-offset), end.Add(-offset))
		}
		switch {
		case err != nil:
			fmt.Fprintf(sb, "**This failed: %v**\n", err)
			continue
		case len(current.values)+len(baseline.values) == 0:
			sb.WriteString("No traffic in either window. Kentik may not keep data for that long, or the devices may no longer be active.\n")
			continue
		case len(current.values) == 0 || len(baseline.values) == 0:
			sb.WriteString("**One of the windows has no data, so this may not be a real change.**\n\n")
		}
		if !current.full && !baseline.full { // else the rest is unknown
			fmt.Fprintf(sb, "Total: %s, baseline %s, change %s (%s)\n\n", formatRate(current.total, q.metric), formatRate(baseline.total, q.metric),
				formatChange(current.total-baseline.total, q.metric), formatPercentChange(current.total, baseline.total))
		}
		writeTrafficChanges(sb, current, baseline, q.metric, alertChangeLimit)
	}
}

// writeAlert describes the alert.
func writeAlert(sb *strings.Builder, a *parsedAlert, policy *alertPolicy, policyErr error) {
	fmt.Fprintf(sb, "# Alert %s\n\n", tableCell(a.ID))
	name := strings.TrimSpace(enumLabel(a.Source.PolicyType, "POLICY_TYPE_") + " " + a.Source.ID)
	switch {
	case policyErr != nil:
		name += fmt.Sprintf(" (its details are unavailable: %v)", policyErr)
	case policy == nil:
		name += " (Kentik has no details of it)"
	case policy.Name != "":
		name = policy.Name + " (" + name + ")"
	}
	fmt.Fprintf(sb, "- Policy: %s\n", tableCell(strings.TrimSpace(name)))
	if policy != nil && policy.Description != "" {
		fmt.Fprintf(sb, "- Policy description: %s\n", truncate(policy.Description, 300))
	}
	state := enumLabel(a.State, "ALERT_STATE_")
	if ack := a.Acknowledgement.State; ack == "ALERT_ACKNOWLEDGEMENT_REQUIRED" {
		state += " (needs acknowledgement)"
	} else if ack == "ALERT_ACKNOWLEDGEMENT_DONE" {
		state += " (acknowledged)"
	}
	severity := enumLabel(a.Severity, "SEVERITY_")
	if a.HighestSeverity != "" && a.HighestSeverity != a.Severity {
		severity += ", at worst " + enumLabel(a.HighestSeverity, "SEVERITY_")
	}
	fmt.Fprintf(sb, "- State: %s\n- Severity: %s\n", cmp.Or(state, "unknown"), cmp.Or(severity, "unknown"))
	for _, t := range []struct{ name, time string }{
		{"First trigger", a.EventStartTimeAt}, {"Started", a.StartTimeAt}, {"Ended", a.EndTimeAt},
	} {
		if v := parseAlertTime(t.time); !v.IsZero() {
			fmt.Fprintf(sb, "- %s: %s UTC\n", t.name, v.Format(queryTimeFormat))
		}
	}
	if len(a.flow.MetricValues) > 0 {
		var values []string
		for _, m := range a.flow.MetricValues {
			values = append(values, m.Name+" "+formatAlertValue(m.Name, m.Value))
		}
		fmt.Fprintf(sb, "- Values: %s\n", tableCell(strings.Join(values, ", ")))
	}
	if s := a.flow.ActivationStatus; s != "" && s != "ACTIVATION_STATUS_UNSPECIFIED" && s != "ACTIVATION_STATUS_NOT_USED_BASELINE" {
		fmt.Fprintf(sb, "- Baseline of the policy: %s", strings.ReplaceAll(enumLabel(s, "ACTIVATION_STATUS_"), "_", " "))
		if a.flow.BaselineValue != nil {
			// The unit is that of the metric of the policy's condition.
			fmt.Fprintf(sb, ", value %s", formatAlertValue("", a.flow.BaselineValue))
		}
		sb.WriteString("\n")
	}
}

// formatAlertValue formats the value of a metric of an alert. Bits are per
// second, as are packets.
func formatAlertValue(metric string, value interface{}) string {
	f, ok := value.(float64)
	switch {
	case !ok:
		return fmt.Sprint(value)
	case strings.Contains(metric, "bits"):
		return formatBitsPerSec(f)
	case strings.HasPrefix(metric, "unique_") && f == math.Trunc(f):
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	return formatRate(f, "")
}

// writeAlertKeys lists what a flow alert fired on.
func writeAlertKeys(sb *strings.Builder, a *parsedAlert, unmapped []string) {
	names := slices.Collect(maps.Keys(a.Flow.Keys))
	for _, d := range unmapped {
		if _, ok := a.Flow.Keys[d]; !ok {
			names = append(names, d)
		}
	}
	if len(names) == 0 {
		return
	}
	slices.Sort(names)
	sb.WriteString("\n| Dimension | Value | Used as filter |\n|---|---|---|\n")
	for _, d := range names {
		used := "yes"
		if slices.Contains(unmapped, d) {
			used = "no"
		}
		fmt.Fprintf(sb, "| %s | %s | %s |\n", tableCell(d), cmp.Or(tableCell(a.Flow.Keys[d].String()), "unknown"), used)
	}
}

// writeNonFlowAlert describes an alert that is not about flows.
func writeNonFlowAlert(sb *strings.Builder, a *parsedAlert) {
	if d := a.dimension(); d != "" {
		fmt.Fprintf(sb, "- Fired on: %s\n", tableCell(d))
	}
	for _, m := range []struct {
		name   string
		values nmsMetrics
	}{{"Values", a.metrics}, {"Previous values", a.previous}} {
		var values []string
		for source, v := range m.values {
			for name, value := range v.Metrics {
				// Their units are unknown.
				values = append(values, fmt.Sprintf("%s %s = %v", source, name, value))
			}
		}
		slices.Sort(values)
		if len(values) > 0 {
			fmt.Fprintf(sb, "- %s: %s\n", m.name, truncate(strings.Join(values, ", "), 1000))
		}
	}

	next := "kentik_list_synthetic_tests or kentik_list_bgp_monitors may tell more, if it is about one of those."
	switch a.Source.PolicyType {
	case "POLICY_TYPE_INTERFACE":
		next = "kentik_get_interface_counters shows the traffic of interfaces."
	case "POLICY_TYPE_DEVICE", "POLICY_TYPE_COMPONENT":
		next = "kentik_get_device shows details of the device."
	case "POLICY_TYPE_AGENT", "POLICY_TYPE_EVENT", "POLICY_TYPE_CUSTOM", "POLICY_TYPE_KMETRICS":
		next = ""
	}
	sb.WriteString("\nThis alert is not about flows, so there is no traffic to show. " + next + "\n")
}
