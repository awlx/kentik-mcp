package tools_test

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
)

const (
	costProvidersURL = "GET " + grpcHost + "/cost/v202308/cost/providers"
	costSummaryURL   = "GET " + grpcHost + "/cost/v202308/cost/summary?date="
)

// cost returns a cost summary. The number fields are JSON, or empty to leave
// them out.
func cost(month, provider, group, connType, site, currency, total, perMbps string) string {
	s := fmt.Sprintf(`{"date":%q,"status":"STATUS_COMPLETE","providerName":%q,"costGroupName":%q,"costGroupConnType":%q,"siteName":%q,"siteMarket":"Europe","currency":%q,"ingressTrafficMbps":1500,"egressTrafficMbps":250.5`,
		month, provider, group, connType, site, currency)
	if total != "" {
		s += `,"totalCost":` + total
	}
	if perMbps != "" {
		s += `,"costPerMbps":` + perMbps
	}
	return s + "}"
}

func costs(rows ...string) string {
	return `{"providers":[` + strings.Join(rows, ",") + `],"invalidCount":0}`
}

func costServer(months map[string]string) *fakeKentik {
	f := &fakeKentik{responses: map[string]string{}}
	for month, resp := range months {
		f.responses[costSummaryURL+month] = resp
	}
	return f
}

// costsOf2025 returns the costs of 2025-03 and 2025-02.
func costsOf2025() *fakeKentik {
	return costServer(map[string]string{
		"2025-03": costs(
			cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "1000", "0.5"), // 2000 Mbps
			cost("2025-03", "Alpha", "A2", "transit", "FRA", "EUR", "3000", "3"),   // 1000 Mbps
			cost("2025-03", "Beta|IX", "B1", "ix", "AMS", "EUR", "500", "1"),       // 500 Mbps
			cost("2025-03", "Gamma", "G1", "transit", "NYC", "USD", "1234567.891", "2"),
			cost("2025-03", "Delta", "D1", "free_pni", "AMS", "EUR", "0", "0"),
		),
		"2025-02": costs(
			cost("2025-02", "Alpha", "A1", "transit", "AMS", "EUR", "800", "0.5"),
			cost("2025-02", "Alpha", "A2", "transit", "FRA", "EUR", "3000", "3"),
			cost("2025-02", "Old", "O1", "transit", "AMS", "EUR", "200", "1"),
			cost("2025-02", "Delta", "D1", "free_pni", "AMS", "EUR", "0", "0"),
		),
	})
}

func TestTransitCost(t *testing.T) {
	f := costsOf2025()
	res := f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2})
	got := text(t, res)
	if res.IsError {
		t.Fatal(got)
	}
	if want := []string{costSummaryURL + "2025-03", costSummaryURL + "2025-02"}; !slices.Equal(f.requests, want) {
		t.Errorf("requests: %v, want %v", f.requests, want)
	}
	checkContains(t, got,
		// 4500 EUR / 3500 Mbps
		"| 2025-03 | 4,500.00 EUR | +12.5% | 1.29 EUR | final |",
		"| 2025-03 | 1,234,567.89 USD | new | 2.00 USD | final |",
		"| 2025-02 | 4,000.00 EUR |  | ",
		"| Alpha | A1 | transit | AMS | 1,000.00 EUR | 22.2% | +25.0% | 0.5000 EUR | 1.50 Gbps | 250.50 Mbps | final |",
		`| Beta\|IX | B1 | ix | AMS | 500.00 EUR | 11.1% | new | 1.00 EUR |`,
		"| Gamma | G1 | transit | NYC | 1,234,567.89 USD | 100.0% | new |",
		"| Delta | D1 | free_pni | AMS | 0.00 EUR | 0.0% | n/a | - |",
		"In 2025-02 but not in 2025-03: Old / O1 / transit / AMS (200.00 EUR)",
		"- Alpha / A2 / transit / FRA: 3.00 EUR per Mbps, 2.3x the average of 1.29, for 3,000.00 EUR a month",
		"- Gamma / G1 / transit / NYC: 2.00 USD, the only one in USD",
		"different currencies are not converted")
	checkAbsent(t, got, "Warning", "estimate", "A1 / transit / AMS: ", "Delta / D1 / free_pni / AMS:", "no cost per Mbps")
	if strings.Index(got, "| A2 |") > strings.Index(got, "| A1 |") {
		t.Errorf("not sorted by cost:\n%s", got)
	}
}

func TestTransitCostGroups(t *testing.T) {
	for groupBy, want := range map[string][]string{
		// 4000 EUR / 3000 Mbps
		"provider":          {"| Provider | Cost |", "| Alpha | 4,000.00 EUR | 88.9% | 1.33 EUR | 3.00 Gbps | 501.00 Mbps |"},
		"connectivity_type": {"| Type | Cost |", "| transit | 4,000.00 EUR |", "| transit | 1,234,567.89 USD |", "| free_pni | 0.00 EUR |"},
		"site":              {"| Site | Cost |", "| AMS | 1,500.00 EUR |", "| FRA | 3,000.00 EUR |"},
		"Site_Market":       {"| Site market | Cost |", "| Europe | 4,500.00 EUR | 100.0% |", "| Europe | 1,234,567.89 USD | 100.0% |"},
	} {
		f := costsOf2025()
		got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 1, "group_by": groupBy}))
		checkContains(t, got, append(want, "Alpha / A2")...)
		checkAbsent(t, got, "vs 2025", "Warning")
		if len(f.requests) != 1 {
			t.Errorf("requests: %v", f.requests)
		}
	}
}

func TestTransitCostFilters(t *testing.T) {
	get := func(args map[string]any) string {
		args["month"], args["trend_months"] = "2025-03", 2
		return text(t, costsOf2025().call(t, "kentik_transit_cost", args))
	}
	got := get(map[string]any{"provider": "ALPHA", "site": "ams"})
	checkContains(t, got, "match the filters", "| 2025-03 | 1,000.00 EUR | +25.0% |", "A1")
	checkAbsent(t, got, "A2", "Beta", "Old")

	got = get(map[string]any{"connectivity_type": "ix"})
	checkContains(t, got, "| 2025-03 | 500.00 EUR | ? |", "| 2025-02 | ? | ? | ? | no matching costs |")

	got = get(map[string]any{"provider": "nope"})
	checkContains(t, got, "No costs of 2025-03 match", `Alpha, Beta\|IX, Delta, Gamma`, "free_pni, ix, transit", "AMS, FRA, NYC")

	// The limit applies to each currency.
	got = get(map[string]any{"limit": 1})
	checkContains(t, got, "| A2 |", "| G1 |", "3 more items are not shown (1,500.00 EUR).", "In 2025-02 but not in 2025-03: Old")
	checkAbsent(t, got, "| A1 |")
}

func TestTransitCostMonths(t *testing.T) {
	for _, tt := range []struct {
		now   string
		month any
		want  []string
	}{
		{"2025-03-31T23:59:59Z", nil, []string{"2025-02", "2025-01", "2024-12"}},
		{"2025-03-31T23:59:59Z", "Current", []string{"2025-03", "2025-02", "2025-01"}},
		{"2025-01-01T00:00:00Z", nil, []string{"2024-12", "2024-11", "2024-10"}},
		{"2025-01-01T00:00:00Z", "2025-01", []string{"2025-01", "2024-12", "2024-11"}},
		{"2025-01-01T00:00:00Z", "2025-02", nil},
	} {
		synctest.Test(t, func(t *testing.T) {
			now, _ := time.Parse(time.RFC3339, tt.now)
			time.Sleep(time.Until(now))
			months := map[string]string{}
			var want []string
			for _, m := range tt.want {
				months[m] = costs(cost(m, "Alpha", "A1", "transit", "AMS", "EUR", "1", "1"))
				want = append(want, costSummaryURL+m)
			}
			f := costServer(months)
			res := f.call(t, "kentik_transit_cost", map[string]any{"month": tt.month})
			if !slices.Equal(f.requests, want) || res.IsError != (tt.want == nil) {
				t.Errorf("%s, %v: requests %v, result %s", tt.now, tt.month, f.requests, text(t, res))
			}
		})
	}
}

func TestTransitCostEstimates(t *testing.T) {
	running := strings.Replace(cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "10", "1"), "COMPLETE", "INCOMPLETE", 1)
	unknown := strings.Replace(cost("2025-03", "Beta", "B1", "transit", "AMS", "EUR", "20", "1"), `"STATUS_COMPLETE"`, `"STATUS_UNSPECIFIED"`, 1)
	f := costServer(map[string]string{"2025-03": costs(running, unknown, cost("2025-03", "Gamma", "G1", "transit", "AMS", "EUR", "30", "1"))})
	got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 1, "group_by": "provider"}))
	checkContains(t, got, "1 of 3 costs are estimates", "| 2025-03 | 60.00 EUR |  | 1.00 EUR | estimate |",
		"| Alpha | 10.00 EUR | 16.7% | 1.00 EUR | 1.50 Gbps | 250.50 Mbps | estimate |", "250.50 Mbps | unknown |", "250.50 Mbps | final |")
}

// TestTransitCostUnknown checks that missing values do not look like zeros.
func TestTransitCostUnknown(t *testing.T) {
	f := costServer(map[string]string{
		"2025-03": costs(
			cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "100", "1"),
			cost("2025-03", "Beta", "B1", "transit", "AMS", "EUR", "", "1"),
			cost("2025-03", "Gamma", "G1", "transit", "AMS", "EUR", "50", `"Infinity"`),
			cost("2025-03", "Credit", "C1", "transit", "AMS", "EUR", "-1500", "0"),
			`{"providerName":"Empty"}`,
		),
		"2025-02": costs(cost("2025-02", "Beta", "B1", "transit", "AMS", "EUR", "90", "1")),
	})
	got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2}))
	checkContains(t, got,
		"| 2025-03 | -1,350.00 EUR + ? | ? | ? | final |",
		"| 2025-03 | 0.00 (unknown currency) + ? | new | ? | unknown |",
		"| Alpha | A1 | transit | AMS | 100.00 EUR | ? |",
		"| Beta | B1 | transit | AMS | 0.00 EUR + ? | ? | ? | ? |",
		"| Gamma | G1 | transit | AMS | 50.00 EUR | ? | new | ? |",
		"| Empty | - | - | - | 0.00 (unknown currency) + ? | ? | new | ? | ? | ? | unknown |",
		"no cost per Mbps, maybe as there is no traffic: Gamma / G1 / transit / AMS (50.00 EUR).",
		"Kentik does not know some costs")
}

func TestTransitCostIncomplete(t *testing.T) {
	alpha := func(month, total string) string {
		return cost(month, "Alpha", "A1", "transit", "AMS", "EUR", total, "1")
	}
	beta := cost("2025-04", "Beta", "B1", "transit", "AMS", "EUR", "5", "1")
	april := costs(alpha("2025-04", "20"), beta)
	get := func(f *fakeKentik) string {
		return text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-04"}))
	}

	// The previous month fails, and the one before has no costs.
	got := get(costServer(map[string]string{"2025-04": april, "2025-02": costs()}))
	checkContains(t, got, "| 2025-04 | 25.00 EUR | ? |", "| 2025-03 | ? | ? | ? | failed |", "| 2025-02 | ? | ? | ? | no data |",
		"| Beta | B1 | transit | AMS | 5.00 EUR | 20.0% | ? |", "Warning: failed to get costs of 2025-03: API error 404")

	// The previous month is incomplete.
	got = get(costServer(map[string]string{"2025-04": april, "2025-02": costs(),
		"2025-03": `{"providers":[` + alpha("2025-03", "10") + `],"invalidCount":2}`}))
	checkContains(t, got, "| 2025-04 | 25.00 EUR | ? |", "| 2025-03 | 10.00 EUR | ? | 1.00 EUR | final, incomplete |",
		"| Alpha | A1 | transit | AMS | 20.00 EUR | 80.0% | ? |", "5.00 EUR | 20.0% | ? |",
		"Warning: the costs of 2025-03 are incomplete: Kentik could not return 2 costs.")

	// The previous month has no costs, which does not make all others new.
	got = get(costServer(map[string]string{"2025-04": april, "2025-03": `{}`, "2025-02": `{}`}))
	checkContains(t, got, "| 2025-04 | 25.00 EUR | ? |", "5.00 EUR | 20.0% | ? |")
	checkAbsent(t, got, "new", "Warning")

	// This month is incomplete, so costs may not be gone.
	got = get(costServer(map[string]string{"2025-02": `{}`, "2025-03": costs(alpha("2025-03", "10")),
		"2025-04": costs(beta, alpha("2025-03", "10"))}))
	checkContains(t, got, "| 2025-04 | 5.00 EUR | ? |", "of 2025-04 are incomplete: Kentik returned 1 costs of other months")
	checkAbsent(t, got, "but not in")

	// A cost group that has the same cost at two sites.
	got = get(costServer(map[string]string{"2025-02": `{}`, "2025-03": `{}`,
		"2025-04": costs(alpha("2025-04", "10"), cost("2025-04", "Alpha", "A1", "transit", "FRA", "EUR", "10", "1"))}))
	checkContains(t, got, "the totals are too high")
}

func TestNoTransitCost(t *testing.T) {
	const summary = costSummaryURL + "2025-03"
	for _, tt := range []struct {
		name               string
		summary, providers string // or empty for an error
		want               string
		wantErr            bool
	}{
		{"not configured", `{"providers":[]}`, `{"providers":[]}`, "No providers are configured", false},
		{"no fields", `{}`, `{}`, "No providers are configured", false},
		{"no data", `{}`, `{"providers":[{"id":"1","name":"Alpha"}]}`, "although 1 cost providers are configured", false},
		{"invalid providers", `{}`, `{"providers":[],"invalidCount":3}`, "although 3 cost providers are configured", false},
		{"invalid", `{"providers":[],"invalidCount":3}`, `{}`, "could not return 3 costs", true},
		{"failed", "", `{}`, "failed to get costs of 2025-03: API error 404", true},
		{"providers failed", `{}`, "", "listing the cost providers failed", true},
		{"malformed", `[]`, `{}`, "parse costs", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := &fakeKentik{responses: map[string]string{}}
			if tt.summary != "" {
				f.responses[summary] = tt.summary
			}
			if tt.providers != "" {
				f.responses[costProvidersURL] = tt.providers
			}
			res := f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03"})
			if res.IsError != tt.wantErr {
				t.Errorf("error: %t", res.IsError)
			}
			checkContains(t, text(t, res), tt.want)
		})
	}
}

func TestTransitCostArguments(t *testing.T) {
	for _, args := range []map[string]any{
		{"month": "2025-13"}, {"month": "2025"}, {"month": "2025-01-01"}, {"month": 7}, {"month": "9999-01"},
		{"trend_months": 0}, {"trend_months": 13}, {"trend_months": 1.5}, {"trend_months": "x"},
		{"group_by": "interface"}, {"limit": 0}, {"provider": true}, {"site": []string{"AMS"}},
	} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_transit_cost", args); !res.IsError || len(f.requests) != 0 {
			t.Errorf("%v accepted: %v, %s", args, f.requests, text(t, res))
		}
	}
}

func TestListCostProviders(t *testing.T) {
	f := &fakeKentik{responses: map[string]string{costProvidersURL: `{"providers":[{"id":"7","name":"Alpha"}],"invalidCount":1}`}}
	checkContains(t, text(t, f.call(t, "kentik_list_cost_providers", nil)), `"name": "Alpha"`, "could not return 1 cost providers")

	forbidden := transport(func(*http.Request) (int, string) { return 403, "no" })
	c := connectWith(t, kentik.Config{HTTPClient: &http.Client{Transport: forbidden}})
	for _, tool := range []string{"kentik_list_cost_providers", "kentik_transit_cost"} {
		var req mcp.CallToolRequest
		req.Params.Name = tool
		res, err := c.CallTool(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Errorf("%s hid an error", tool)
		}
		checkContains(t, text(t, res), "API error 403: no", "lack access to Connectivity Costs")
	}
}
