package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	costPath    = "/cost/v202308/cost"
	monthFormat = "2006-01"
)

func registerCostTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_list_cost_providers",
		mcp.WithDescription("List the providers configured in Kentik's Connectivity Costs module, with their IDs. For what they cost, see kentik_transit_cost."),
		mcp.WithString("search", mcp.Description("Only show providers whose name or ID contains this")),
		mcp.WithNumber("limit", mcp.Description("Number of providers to show (1-200). Default: 50")),
	), makeListCostProvidersHandler(client))

	s.AddTool(mcp.NewTool("kentik_transit_cost",
		mcp.WithDescription("Show what transit, IX and peering providers cost per month, and where the money goes: cost, cost per Mbps, billed traffic, the trend over recent months, and the most expensive items per Mbps. Needs providers with prices in Kentik's Connectivity Costs module."),
		mcp.WithString("month",
			mcp.Description("Billing month as YYYY-MM, or 'current' for an estimate of the running one. Default: last month"),
		),
		mcp.WithNumber("trend_months",
			mcp.Description("Number of months in the trend, up to and including the given one (1-12). Each takes a request. Default: 3"),
		),
		mcp.WithString("group_by",
			mcp.Description("What to show costs by: cost_group (default, the most detailed), provider, connectivity_type, site or site_market"),
		),
		mcp.WithString("provider", mcp.Description("Filter by provider name substring")),
		mcp.WithString("connectivity_type", mcp.Description("Filter by connectivity type substring, e.g. 'transit', 'ix' or 'pni'")),
		mcp.WithString("site", mcp.Description("Filter by site name substring")),
		mcp.WithNumber("limit", mcp.Description("Number of items to show per currency (1-200). Default: 25")),
	), makeTransitCostHandler(client))
}

func makeListCostProvidersHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		search, err := optionalFilter(request, "search")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		limit, err := optionalInt(request, "limit", 50, 1, 200)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6(ctx, "GET", costPath+"/providers", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list cost providers: %v", costError(err))), nil
		}
		var resp struct {
			Providers []struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"providers"`
			InvalidCount int `json:"invalidCount"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse cost providers: %v", err)), nil
		}
		providers := resp.Providers
		search = strings.ToLower(search)
		providers = slices.DeleteFunc(providers, func(p struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		}) bool {
			return !strings.Contains(strings.ToLower(p.Name+"\n"+p.ID), search)
		})

		var sb strings.Builder
		switch {
		case len(resp.Providers) == 0 && resp.InvalidCount == 0:
			sb.WriteString("No providers are configured in Kentik's Connectivity Costs module.\n")
		case len(providers) == 0:
			fmt.Fprintf(&sb, "None of the %d cost providers match the search.\n", len(resp.Providers))
		default:
			fmt.Fprintf(&sb, "## Cost Providers (%d)\n\n| ID | Name |\n|---|---|\n", len(providers))
			for _, p := range providers[:min(limit, len(providers))] {
				fmt.Fprintf(&sb, "| %s | %s |\n", truncate(cmp.Or(p.ID, "?"), 40), truncate(cmp.Or(p.Name, "(no name)"), 100))
			}
			if len(providers) > limit {
				fmt.Fprintf(&sb, "\n%d more are not shown. Use search or limit to see them.\n", len(providers)-limit)
			}
		}
		return addWarning(mcp.NewToolResultText(sb.String()), incompleteWarning(resp.InvalidCount, "cost providers")), nil
	}
}

func makeTransitCostHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		text, err := costReport(ctx, client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}
}

// maxErrorLength is the most characters of an error to show, as they can
// include whole responses.
const maxErrorLength = 300

// costError shortens a failure to access costs, and explains it.
func costError(err error) error {
	msg := err.Error()
	if r := []rune(msg); len(r) > maxErrorLength {
		msg = string(r[:maxErrorLength-3]) + "..."
	}
	if strings.Contains(err.Error(), "API error 403") {
		msg += " (the user may lack access to Connectivity Costs in Kentik)"
	}
	return errors.New(msg)
}

// costNumber is a number that may be unknown. Protobuf JSON leaves out zeros,
// so absent numbers are 0. Unknown are null, and the strings that it uses for
// numbers like NaN, e.g. of a cost without traffic.
type costNumber struct {
	v       float64
	unknown bool
}

func (n *costNumber) UnmarshalJSON(data []byte) error {
	f, err := strconv.ParseFloat(strings.Trim(string(data), `"`), 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		*n = costNumber{unknown: true}
	} else {
		*n = costNumber{v: f}
	}
	return nil
}

// plus adds numbers. The sum is unknown if either of them is.
func (n costNumber) plus(m costNumber) costNumber {
	return costNumber{v: n.v + m.v, unknown: n.unknown || m.unknown}
}

func (n costNumber) isZero() bool { return !n.unknown && n.v == 0 }

// costSummary is the cost of a cost group at a site in a month.
type costSummary struct {
	Date        string     `json:"date"`
	Status      string     `json:"status"`
	Cost        costNumber `json:"totalCost"`
	Currency    string     `json:"currency"`
	CostPerMbps costNumber `json:"costPerMbps"`
	Provider    string     `json:"providerName"`
	Group       string     `json:"costGroupName"`
	ConnType    string     `json:"costGroupConnType"`
	Site        string     `json:"siteName"`
	Market      string     `json:"siteMarket"`
	In          costNumber `json:"ingressTrafficMbps"`
	Out         costNumber `json:"egressTrafficMbps"`
}

// costMonth holds the costs of a month. If it is incomplete, the costs may
// not be all there are, and the warning says why.
type costMonth struct {
	month   string // as YYYY-MM
	all     []costSummary
	rows    []costSummary // those that match the filters
	err     error
	warning string
}

func (m *costMonth) complete() bool { return m.err == nil && m.warning == "" }

func getCostMonth(ctx context.Context, client *kentik.Client, month string) *costMonth {
	m := &costMonth{month: month}
	data, err := client.V6(ctx, "GET", costPath+"/summary?date="+url.QueryEscape(month), nil)
	if err != nil {
		m.err = costError(err)
		return m
	}
	var resp struct {
		Providers    []costSummary `json:"providers"`
		InvalidCount int           `json:"invalidCount"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		m.err = fmt.Errorf("parse costs: %w", err)
		return m
	}
	var warnings []string
	if resp.InvalidCount > 0 {
		warnings = append(warnings, fmt.Sprintf("Kentik could not return %d costs", resp.InvalidCount))
	}
	other := 0
	for _, r := range resp.Providers {
		if r.Date != "" && !strings.HasPrefix(r.Date, month) {
			other++
			continue
		}
		r.Currency = strings.ToUpper(strings.TrimSpace(r.Currency))
		if r.Currency == "" {
			r.Currency = "(unknown currency)"
		}
		m.all = append(m.all, r)
	}
	if other > 0 {
		warnings = append(warnings, fmt.Sprintf("Kentik returned %d costs of other months, which are left out", other))
	}
	m.rows = m.all
	m.warning = strings.Join(warnings, ", and ")
	return m
}

// costItem is the total of some costs in the same currency.
type costItem struct {
	names    []string
	currency string
	cost     float64
	unknown  int // number of costs that are missing in cost
	in, out  costNumber
	statuses map[string]bool

	// What the cost per Mbps is calculated from: costs and the traffic that
	// Kentik charged them for, as implied by its cost per Mbps. The API does
	// not say which direction that is.
	ratedCost, ratedMbps float64
	noTraffic            bool // if some costs in ratedCost are for no traffic
	free                 bool // if there are free links, which are left out
	partial              bool // if other costs are left out, as their traffic is unknown
}

func (i *costItem) add(r costSummary) {
	if len(i.statuses) == 0 {
		i.in, i.out = r.In, r.Out
		i.statuses = make(map[string]bool)
	} else {
		i.in, i.out = i.in.plus(r.In), i.out.plus(r.Out)
	}
	i.statuses[r.Status] = true
	if r.Cost.unknown {
		i.unknown++
		i.partial = true
		return
	}
	cost, rate := r.Cost.v, 0.0
	if !r.CostPerMbps.unknown {
		rate = r.CostPerMbps.v
	}
	i.cost += cost
	switch {
	case cost == 0:
		i.free = true
	case rate != 0 && cost/rate > 0:
		i.ratedCost += cost
		i.ratedMbps += cost / rate
	case r.In.isZero() && r.Out.isZero(): // an idle link or a credit
		i.ratedCost += cost
		i.noTraffic = true
	default:
		i.partial = true
	}
}

// rate returns the cost per Mbps, or 0 if unknown. It may be partial.
func (i *costItem) rate() float64 {
	if i.ratedMbps == 0 {
		return 0
	}
	return i.ratedCost / i.ratedMbps
}

func (i *costItem) status() string {
	switch {
	case i.statuses["STATUS_INCOMPLETE"]:
		return "estimate"
	case len(i.statuses) == 1 && i.statuses["STATUS_COMPLETE"]:
		return "final"
	}
	return "unknown"
}

func (i *costItem) name() string {
	var known []string
	for _, n := range i.names {
		if n != "" {
			known = append(known, n)
		}
	}
	return cmp.Or(strings.Join(known, " / "), "(no name)")
}

func (i *costItem) formatCost() string {
	s := formatMoney(i.cost) + " " + i.currency
	if i.unknown > 0 {
		return s + " + ?"
	}
	return s
}

func (i *costItem) formatRate() string {
	switch {
	case i.ratedMbps > 0:
		s := formatCostPerMbps(i.rate()) + " " + i.currency
		if i.partial {
			s += " (partial)"
		}
		return s
	case i.partial:
		return "?"
	case i.noTraffic:
		return "no paid traffic"
	}
	return "-" // it is free
}

// changeSince formats the change of the cost since then, which is nil if
// there was no cost.
func (i *costItem) changeSince(then *costItem) string {
	switch {
	case then == nil:
		return "new"
	case i.unknown > 0 || then.unknown > 0:
		return "?"
	case then.cost <= 0: // a percentage of a credit makes no sense
		return "n/a"
	}
	return formatPercentChange(i.cost, then.cost)
}

// costGroupings are the choices for group_by.
var costGroupings = map[string]struct {
	columns []string
	names   func(r costSummary) []string
}{
	"cost_group": {[]string{"Provider", "Cost group", "Type", "Site"}, func(r costSummary) []string {
		return []string{r.Provider, r.Group, r.ConnType, r.Site}
	}},
	"provider":          {[]string{"Provider"}, func(r costSummary) []string { return []string{r.Provider} }},
	"connectivity_type": {[]string{"Type"}, func(r costSummary) []string { return []string{r.ConnType} }},
	"site":              {[]string{"Site"}, func(r costSummary) []string { return []string{r.Site} }},
	"site_market":       {[]string{"Site market"}, func(r costSummary) []string { return []string{r.Market} }},
}

// costItems totals rows by names and currency, with the highest costs of each
// currency first.
func costItems(rows []costSummary, names func(r costSummary) []string) []*costItem {
	byKey := make(map[string]*costItem)
	var items []*costItem
	for _, r := range rows {
		n := names(r)
		key := costKey(n, r.Currency)
		i := byKey[key]
		if i == nil {
			i = &costItem{names: n, currency: r.Currency}
			byKey[key] = i
			items = append(items, i)
		}
		i.add(r)
	}
	slices.SortStableFunc(items, func(a, b *costItem) int {
		return cmp.Or(
			cmp.Compare(a.currency, b.currency),
			cmp.Compare(b.cost, a.cost),
			slices.Compare(a.names, b.names))
	})
	return items
}

func costKey(names []string, currency string) string {
	return strings.Join(names, "\x00") + "\x00" + currency
}

// indexCosts returns the items by costKey.
func indexCosts(items []*costItem) map[string]*costItem {
	m := make(map[string]*costItem, len(items))
	for _, i := range items {
		m[costKey(i.names, i.currency)] = i
	}
	return m
}

func noNames(costSummary) []string { return nil }

// requestedMonth gets the month argument as the first day of that month.
func requestedMonth(request mcp.CallToolRequest) (time.Time, error) {
	s, err := optionalString(request, "month")
	if err != nil {
		return time.Time{}, err
	}
	now := time.Now().UTC()
	current := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
	switch strings.ToLower(s) {
	case "":
		return current.AddDate(0, -1, 0), nil
	case "current":
		return current, nil
	}
	month, err := time.Parse(monthFormat, s)
	if err != nil {
		return time.Time{}, errors.New("month must be like '2025-01', or 'current'")
	}
	if month.After(current) {
		return time.Time{}, errors.New("month is in the future")
	}
	return month, nil
}

func costReport(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest) (string, error) {
	last, err := requestedMonth(request)
	if err != nil {
		return "", err
	}
	trend, err := optionalInt(request, "trend_months", 3, 1, 12)
	if err != nil {
		return "", err
	}
	groupBy, err := optionalChoice(request, "group_by", "cost_group", "provider", "connectivity_type", "site", "site_market")
	if err != nil {
		return "", err
	}
	limit, err := optionalInt(request, "limit", 25, 1, 200)
	if err != nil {
		return "", err
	}
	filters := []struct {
		key, value string
		field      func(r costSummary) string
	}{
		{key: "provider", field: func(r costSummary) string { return r.Provider }},
		{key: "connectivity_type", field: func(r costSummary) string { return r.ConnType }},
		{key: "site", field: func(r costSummary) string { return r.Site }},
	}
	filtered := false
	for i := range filters {
		value, err := optionalFilter(request, filters[i].key)
		if err != nil {
			return "", err
		}
		filters[i].value = strings.ToLower(value)
		filtered = filtered || value != ""
	}
	matches := func(r costSummary) bool {
		for _, f := range filters {
			if !strings.Contains(strings.ToLower(f.field(r)), f.value) {
				return false
			}
		}
		return true
	}

	current := getCostMonth(ctx, client, last.Format(monthFormat))
	if current.err != nil {
		return "", fmt.Errorf("failed to get costs of %s: %w", current.month, current.err)
	}
	if len(current.all) == 0 {
		return noCosts(ctx, client, current)
	}

	// The newest month comes first.
	months := []*costMonth{current}
	for n := 1; n < trend; n++ {
		months = append(months, getCostMonth(ctx, client, last.AddDate(0, -n, 0).Format(monthFormat)))
	}
	found := false
	for _, m := range months {
		m.rows = slices.DeleteFunc(slices.Clone(m.all), func(r costSummary) bool { return !matches(r) })
		found = found || len(m.rows) > 0
	}
	if !found {
		return noMatchingCosts(months), nil
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "## Connectivity Cost in %s by %s\n\n", current.month, strings.ReplaceAll(groupBy, "_", " "))
	if filtered {
		sb.WriteString("Only costs that match the filters are included.\n\n")
	}
	if estimates := countEstimates(current.rows); estimates > 0 {
		fmt.Fprintf(&sb, "**%d of %d costs are estimates, as their billing cycle is not over.**\n\n", estimates, len(current.rows))
	}
	writeCostTrend(&sb, months, filtered)

	var previous *costMonth
	if len(months) > 1 {
		previous = months[1]
	}
	writeCostItems(&sb, current, previous, groupBy, limit)
	if len(current.rows) > 0 {
		writeExpensive(&sb, current)
	}
	writeCostNotes(&sb, months)
	return sb.String(), nil
}

func countEstimates(rows []costSummary) int {
	n := 0
	for _, r := range rows {
		if r.Status == "STATUS_INCOMPLETE" {
			n++
		}
	}
	return n
}

// noCosts explains why a month has no costs at all.
func noCosts(ctx context.Context, client *kentik.Client, m *costMonth) (string, error) {
	if m.warning != "" {
		return "", fmt.Errorf("no costs of %s are available: %s", m.month, m.warning)
	}
	data, err := client.V6(ctx, "GET", costPath+"/providers", nil)
	if err != nil {
		return "", fmt.Errorf("Kentik has no costs of %s, and listing the cost providers failed: %w", m.month, costError(err))
	}
	var resp struct {
		Providers    []json.RawMessage `json:"providers"`
		InvalidCount int               `json:"invalidCount"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("Kentik has no costs of %s, and parsing the cost providers failed: %w", m.month, err)
	}
	if n := len(resp.Providers) + resp.InvalidCount; n > 0 {
		return fmt.Sprintf("Kentik has no costs of %s, although %d cost providers are configured. It is not known what they cost. Try another month, or month \"current\" if they were configured recently.\n", m.month, n), nil
	}
	return "No providers are configured in Kentik's Connectivity Costs module, so Kentik does not know any costs. Providers and their prices can be added in the portal at Edge > Connectivity Costs.\n", nil
}

// noMatchingCosts lists what can be filtered by.
func noMatchingCosts(months []*costMonth) string {
	var sb strings.Builder
	period := "of " + months[0].month
	if len(months) > 1 {
		period = fmt.Sprintf("from %s to %s", months[len(months)-1].month, months[0].month)
	}
	fmt.Fprintf(&sb, "No costs %s match the filters. There are costs for:\n", period)
	for _, f := range []struct{ name, groupBy string }{
		{"Providers", "provider"}, {"Connectivity types", "connectivity_type"}, {"Sites", "site"},
	} {
		var names []string
		for _, m := range months {
			for _, r := range m.all {
				if n := truncate(costGroupings[f.groupBy].names(r)[0], 60); n != "" && !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
		slices.Sort(names)
		more := ""
		if len(names) > 50 {
			names, more = names[:50], fmt.Sprintf(", and %d more", len(names)-50)
		}
		fmt.Fprintf(&sb, "- %s: %s%s\n", f.name, strings.Join(names, ", "), more)
	}
	writeCostWarnings(&sb, months)
	return sb.String()
}

// writeCostTrend writes the totals of each month, by currency.
func writeCostTrend(sb *strings.Builder, months []*costMonth, filtered bool) {
	sb.WriteString("### Total\n\n| Month | Cost | Change | Cost per Mbps | Status |\n|---|---:|---:|---:|---|\n")
	for n, m := range months {
		totals := costItems(m.rows, noNames)
		if len(totals) == 0 {
			status := "no data"
			switch {
			case m.err != nil:
				status = "failed"
			case m.warning != "":
				status = "incomplete"
			case filtered && len(m.all) > 0:
				status = "no matching costs"
			}
			fmt.Fprintf(sb, "| %s | ? | ? | ? | %s |\n", m.month, status)
			continue
		}
		for _, t := range totals {
			change := "?"
			if n+1 < len(months) {
				if before := months[n+1]; m.complete() && before.complete() && len(before.rows) > 0 {
					change = t.changeSince(indexCosts(costItems(before.rows, noNames))[costKey(nil, t.currency)])
				}
			} else {
				change = ""
			}
			status := t.status()
			if !m.complete() {
				status += ", incomplete"
			}
			fmt.Fprintf(sb, "| %s | %s | %s | %s | %s |\n", m.month, tableCell(t.formatCost()), change, tableCell(t.formatRate()), status)
		}
	}
	sb.WriteString("\n")
}

// writeCostItems writes the costs of a month. The previous one may be nil.
func writeCostItems(sb *strings.Builder, current, previous *costMonth, groupBy string, limit int) {
	grouping := costGroupings[groupBy]
	items := costItems(current.rows, grouping.names)
	totals := indexCosts(costItems(current.rows, noNames))
	var before []*costItem
	if previous != nil {
		before = costItems(previous.rows, grouping.names)
	}
	beforeByKey := indexCosts(before)

	// If there are several currencies, show the top of each.
	shown := make(map[string]int)
	var hidden []*costItem

	columns := append(slices.Clone(grouping.columns), "Cost", "Share")
	align := strings.Repeat("---|", len(grouping.columns)) + "---:|---:|"
	if previous != nil {
		columns = append(columns, "vs "+previous.month)
		align += "---:|"
	}
	columns = append(columns, "Cost per Mbps", "In", "Out", "Status")
	fmt.Fprintf(sb, "### Costs\n\n")
	if len(items) == 0 {
		fmt.Fprintf(sb, "No costs of %s match the filters.\n", current.month)
	} else {
		fmt.Fprintf(sb, "| %s |\n|%s---:|---:|---:|---|\n", strings.Join(columns, " | "), align)
	}
	for _, i := range items {
		if shown[i.currency] >= limit {
			hidden = append(hidden, i)
			continue
		}
		shown[i.currency]++
		var cells []string
		for _, n := range i.names {
			cells = append(cells, truncate(cmp.Or(n, "-"), 60))
		}
		share := "?"
		if t := totals[costKey(nil, i.currency)]; t.unknown == 0 && t.cost > 0 {
			share = fmt.Sprintf("%.1f%%", i.cost/t.cost*100)
		}
		cells = append(cells, tableCell(i.formatCost()), share)
		if previous != nil {
			change := "?"
			if current.complete() && previous.complete() && len(before) > 0 {
				change = i.changeSince(beforeByKey[costKey(i.names, i.currency)])
			}
			cells = append(cells, change)
		}
		cells = append(cells, tableCell(i.formatRate()), formatMbps(i.in), formatMbps(i.out), i.status())
		fmt.Fprintf(sb, "| %s |\n", strings.Join(cells, " | "))
	}
	if len(hidden) > 0 {
		var costs []string
		byCurrency := make(map[string]*costItem)
		for _, i := range hidden {
			h := byCurrency[i.currency]
			if h == nil {
				h = &costItem{currency: i.currency}
				byCurrency[i.currency] = h
			}
			h.cost += i.cost
			h.unknown += i.unknown
		}
		for _, i := range hidden { // sorted by currency
			if h := byCurrency[i.currency]; h != nil {
				costs = append(costs, h.formatCost())
				delete(byCurrency, i.currency)
			}
		}
		fmt.Fprintf(sb, "\n%d more items are not shown (%s).\n", len(hidden), strings.Join(costs, ", "))
	}
	if current.complete() {
		var gone []string
		now := indexCosts(items)
		for _, i := range before {
			if now[costKey(i.names, i.currency)] == nil {
				gone = append(gone, fmt.Sprintf("%s (%s)", truncate(i.name(), 60), i.formatCost()))
			}
		}
		if n := len(gone); n > 0 {
			if n > 10 {
				gone = append(gone[:10], fmt.Sprintf("and %d more", n-10))
			}
			fmt.Fprintf(sb, "\nIn %s but not in %s: %s.\n", previous.month, current.month, strings.Join(gone, ", "))
		}
	}
	sb.WriteString("\n")
}

// writeExpensive writes which costs are the highest per Mbps.
func writeExpensive(sb *strings.Builder, m *costMonth) {
	const top = 5
	byCurrency := make(map[string][]*costItem)
	var currencies, idle, unranked []string
	for _, i := range costItems(m.rows, costGroupings["cost_group"].names) {
		switch {
		case i.partial && (i.cost > 0 || i.unknown > 0):
			unranked = append(unranked, fmt.Sprintf("%s (%s, per Mbps: %s)", truncate(i.name(), 60), i.formatCost(), i.formatRate()))
		case i.partial: // a credit
		case i.rate() > 0:
			if byCurrency[i.currency] == nil {
				currencies = append(currencies, i.currency)
			}
			byCurrency[i.currency] = append(byCurrency[i.currency], i)
		case i.cost > 0:
			idle = append(idle, fmt.Sprintf("%s (%s)", truncate(i.name(), 60), i.formatCost()))
		}
	}

	sb.WriteString("### Most Expensive per Mbps\n\n")
	if len(currencies) == 0 {
		sb.WriteString("There is nothing to rank, as no cost per Mbps is known in full.\n")
	}
	for _, currency := range currencies {
		items := byCurrency[currency]
		if len(items) == 1 {
			fmt.Fprintf(sb, "- %s: %s per Mbps, the only ranked one in %s\n", tableCell(items[0].name()), items[0].formatRate(), currency)
			continue
		}
		var cost, mbps float64
		for _, i := range items {
			cost += i.ratedCost
			mbps += i.ratedMbps
		}
		average := cost / mbps
		slices.SortStableFunc(items, func(a, b *costItem) int { return cmp.Compare(b.rate(), a.rate()) })
		for _, i := range items[:min(top, len(items))] {
			if i.rate() <= average*1.001 && i != items[0] {
				break // no more above the average
			}
			fmt.Fprintf(sb, "- %s: %s per Mbps, %.1fx the average of %s of those ranked, for %s a month\n", truncate(i.name(), 60),
				i.formatRate(), i.rate()/average, formatCostPerMbps(average), i.formatCost())
		}
	}
	if len(currencies) > 0 {
		sb.WriteString("\nThese are candidates to move traffic to cheaper links or to peering. Check the contract first: below a commit or with a flat rate, moving traffic saves nothing, and the cost per Mbps may be high only because the link is hardly used.\n")
	}
	for _, l := range []struct {
		items []string
		what  string
	}{
		{idle, "Paid for, but with no paid traffic"},
		{unranked, "Not ranked, as the cost or traffic of some of their links is unknown"},
	} {
		if n := len(l.items); n > 0 {
			if n > 10 {
				l.items = append(l.items[:10], fmt.Sprintf("and %d more", n-10))
			}
			fmt.Fprintf(sb, "\n%s: %s.\n", l.what, strings.Join(l.items, ", "))
		}
	}
}

func writeCostNotes(sb *strings.Builder, months []*costMonth) {
	sb.WriteString("\nTraffic is the percentile that is billed (95th by default), not the average. Cost per Mbps includes what is paid for idle links.")
	currencies, unknown, repeated, free, partial := make(map[string]bool), false, false, false, false
	for _, m := range months {
		for _, t := range costItems(m.rows, noNames) {
			free = free || t.free && t.ratedMbps > 0
			partial = partial || t.partial
		}
		seen := make(map[string]bool)
		for _, r := range m.rows {
			currencies[r.Currency] = true
			unknown = unknown || r.Cost.unknown
			// The API does not say if costs are those of the whole cost group.
			if !r.Cost.unknown && r.Cost.v > 0 {
				key := fmt.Sprintf("%q %v", []string{r.Provider, r.Group, r.ConnType, r.Currency}, r.Cost.v)
				repeated = repeated || seen[key]
				seen[key] = true
			}
		}
	}
	if free {
		sb.WriteString(" It leaves out the traffic of free links, unlike In and Out.")
	}
	if len(currencies) > 1 {
		sb.WriteString(" Costs in different currencies are not converted or added up.")
	}
	sb.WriteString("\n")
	if partial {
		sb.WriteString("\nWarning: for some links, Kentik does not know the cost, or which traffic it is for. A cost per Mbps that leaves them out is partial.\n")
	}
	if unknown {
		sb.WriteString("\nWarning: Kentik does not know some costs (?), which are missing in the totals.\n")
	}
	if repeated {
		sb.WriteString("\nWarning: some cost groups have the same cost several times, e.g. at different sites. If Kentik repeats the cost of the whole group, the totals are too high.\n")
	}
	writeCostWarnings(sb, months)
}

// writeCostWarnings writes which months are incomplete, and why.
func writeCostWarnings(sb *strings.Builder, months []*costMonth) {
	for _, m := range months {
		if m.err != nil {
			fmt.Fprintf(sb, "\nWarning: failed to get costs of %s: %v\n", m.month, m.err)
		} else if m.warning != "" {
			fmt.Fprintf(sb, "\nWarning: the costs of %s are incomplete: %s.\n", m.month, m.warning)
		}
	}
}

func formatMbps(n costNumber) string {
	if n.unknown {
		return "?"
	}
	return formatBitsPerSec(n.v * 1e6)
}

func formatCostPerMbps(v float64) string {
	if math.Abs(v) < 1 {
		return fmt.Sprintf("%.4f", v)
	}
	return formatMoney(v)
}

// formatMoney formats v like 1,234.50.
func formatMoney(v float64) string {
	s := strconv.FormatFloat(math.Abs(v), 'f', 2, 64)
	for i := len(s) - 6; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if v < 0 {
		s = "-" + s
	}
	return s
}
