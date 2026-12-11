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
		"- Alpha / A2 / transit / FRA: 3.00 EUR per Mbps, 2.3x the average of 1.29 of those ranked, for 3,000.00 EUR a month",
		"- Gamma / G1 / transit / NYC: 2.00 USD per Mbps, the only ranked one in USD",
		"leaves out the traffic of free links, unlike In and Out",
		"different currencies are not converted")
	checkAbsent(t, got, "Warning", "estimate", "A1 / transit / AMS: ", "Delta / D1 / free_pni / AMS:", "no paid traffic", "partial")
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
	checkContains(t, got, "No costs from 2025-02 to 2025-03 match", `Alpha, Beta\|IX, Delta, Gamma, Old`, "free_pni, ix, transit", "AMS, FRA, NYC")

	// Earlier costs show up even if there are none now.
	got = get(map[string]any{"provider": "old"})
	checkContains(t, got, "| 2025-03 | ? | ? | ? | no matching costs |", "| 2025-02 | 200.00 EUR |",
		"No costs of 2025-03 match the filters.", "In 2025-02 but not in 2025-03: Old / O1")
	checkAbsent(t, got, "There are costs for", "Most Expensive", "| Provider |")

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
			cost("2025-03", "Beta", "B1", "transit", "AMS", "EUR", "null", "1"),
			cost("2025-03", "Gamma", "G1", "transit", "AMS", "EUR", "50", `"Infinity"`),
			cost("2025-03", "Credit", "C1", "transit", "AMS", "EUR", "-1500", "0"),
			`{"providerName":"Empty"}`,
		),
		"2025-02": costs(cost("2025-02", "Beta", "B1", "transit", "AMS", "EUR", "90", "1")),
	})
	got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2}))
	checkContains(t, got,
		"| 2025-03 | -1,350.00 EUR + ? | ? | 1.00 EUR (partial) | final |",
		"| 2025-03 | 0.00 (unknown currency) | new | - | unknown |",
		"| Alpha | A1 | transit | AMS | 100.00 EUR | ? |",
		"| Beta | B1 | transit | AMS | 0.00 EUR + ? | ? | ? | ? |",
		"| Gamma | G1 | transit | AMS | 50.00 EUR | ? | new | ? |",
		"| Empty | - | - | - | 0.00 (unknown currency) | ? | new | - | 0.00 bps | 0.00 bps | unknown |",
		"Not ranked, as the cost or traffic of some of their links is unknown: Gamma / G1 / transit / AMS (50.00 EUR, per Mbps: ?), Beta / B1 / transit / AMS (0.00 EUR + ?, per Mbps: ?).",
		"A cost per Mbps that leaves them out is partial",
		"Kentik does not know some costs")
}

// TestCostPerMbps checks the cost per Mbps of several costs.
func TestCostPerMbps(t *testing.T) {
	row := func(group, total, perMbps string) string {
		return cost("2025-03", "Alpha", group, "transit", "AMS", "EUR", total, perMbps)
	}
	idle := func(group, total string) string {
		return strings.NewReplacer("1500", "0", "250.5", "0").Replace(row(group, total, "0"))
	}
	for _, tt := range []struct {
		name         string
		rows         []string
		want, absent []string
	}{
		{"free link", []string{row("A1", "100", "2"), row("A2", "0", "0")},
			[]string{"100.00 EUR | 100.0% | 2.00 EUR | 3.00 Gbps |", "It leaves out the traffic of free links"}, []string{"partial"}},
		{"only free links", []string{row("A1", "0", "0")},
			[]string{"0.00 EUR | ? | - |"}, []string{"leaves out", "partial", "Paid for"}},
		{"idle link", []string{row("A1", "100", "2"), idle("A2", "60")},
			[]string{"160.00 EUR | 100.0% | 3.20 EUR |", "Paid for, but with no paid traffic: Alpha / A2 / transit / AMS (60.00 EUR)."}, []string{"partial", "Not ranked", "leaves out"}},
		{"only idle links", []string{idle("A1", "60")},
			[]string{"| 60.00 EUR | 100.0% | no paid traffic |", "nothing to rank"}, []string{"partial", "candidates"}},
		{"credit", []string{row("A1", "100", "2"), idle("A2", "-25")},
			[]string{"| 75.00 EUR | 100.0% | 1.50 EUR |"}, []string{"partial", "Paid for"}},
		{"high credit", []string{row("A1", "100", "2"), idle("A2", "-300")},
			[]string{"| -200.00 EUR | ? | -4.00 EUR |"}, []string{"partial"}},
		{"credit and idle link", []string{idle("A1", "100"), idle("A2", "-25")},
			[]string{"| 75.00 EUR | 100.0% | no paid traffic |"}, []string{"partial"}},
		{"credit with traffic", []string{row("A1", "100", "2"), row("A1", "-25", "0")},
			[]string{"| 75.00 EUR | 100.0% | 2.00 EUR (partial) |", "Not ranked, as the cost or traffic of some of their links is unknown: Alpha / A1 / transit / AMS (75.00 EUR, per Mbps: 2.00 EUR (partial))."}, []string{"Paid for", "candidates"}},
		{"credit with a rate", []string{row("A1", "100", "2"), row("A2", "-25", "-1")}, // 50 and 25 Mbps
			[]string{"| 75.00 EUR | 100.0% | 1.00 EUR |"}, []string{"partial"}},
		{"unknown cost", []string{row("A1", "100", "2"), row("A1", "null", "2")},
			[]string{"| 100.00 EUR + ? | ? | 2.00 EUR (partial) |", "Not ranked"}, []string{"Paid for"}},
		{"traffic without rate", []string{row("A1", "100", "2"), row("A2", "60", "")},
			[]string{"| 160.00 EUR | 100.0% | 2.00 EUR (partial) |", "unknown: Alpha / A2 / transit / AMS (60.00 EUR, per Mbps: ?)."}, []string{"Paid for"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := costServer(map[string]string{"2025-03": costs(tt.rows...)})
			got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 1, "group_by": "provider"}))
			checkContains(t, got, tt.want...)
			checkAbsent(t, got, tt.absent...)
		})
	}
}

func TestCostNamesTruncated(t *testing.T) {
	long := strings.Repeat("n", 200)
	f := costServer(map[string]string{
		"2025-03": costs(cost("2025-03", long, "A1", "transit", "AMS", "EUR", "1", "1"), cost("2025-03", "Alpha", "A2", "transit", "AMS", "EUR", "5", "1")),
		"2025-02": costs(cost("2025-02", long+"x", "A1", "transit", "AMS", "EUR", "1", "1")),
	})
	got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2}))
	checkAbsent(t, got, strings.Repeat("n", 61))
	checkContains(t, got, strings.Repeat("n", 57)+"...", "In 2025-02 but not in 2025-03: "+strings.Repeat("n", 57)+"...")
	got = text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2, "site": "nope"}))
	checkAbsent(t, got, strings.Repeat("n", 61))
}

// TestOmittedCostZeros checks that numbers left out, as protobuf JSON does
// with zeros, are 0, and that null ones are unknown.
func TestOmittedCostZeros(t *testing.T) {
	paid := cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "100", "2")
	free := `{"date":"2025-03","status":"STATUS_COMPLETE","providerName":"Free","costGroupName":"F1","costGroupConnType":"free_pni","siteName":"AMS","currency":"EUR"}`
	f := costServer(map[string]string{
		"2025-03": costs(paid, free),
		"2025-02": costs(cost("2025-02", "Alpha", "A1", "transit", "AMS", "EUR", "50", "2"), strings.ReplaceAll(free, "2025-03", "2025-02")),
	})
	got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2}))
	checkContains(t, got,
		"| 2025-03 | 100.00 EUR | +100.0% | 2.00 EUR | final |",
		"| Alpha | A1 | transit | AMS | 100.00 EUR | 100.0% | +100.0% | 2.00 EUR | 1.50 Gbps | 250.50 Mbps | final |",
		"| Free | F1 | free_pni | AMS | 0.00 EUR | 0.0% | n/a | - | 0.00 bps | 0.00 bps | final |")
	checkAbsent(t, got, "?", "partial", "Warning")

	for _, v := range []string{"null", `"NaN"`, `"Infinity"`, `"-Infinity"`, `"x"`} {
		row := strings.Replace(paid, `"ingressTrafficMbps":1500`, `"ingressTrafficMbps":`+v, 1)
		f := costServer(map[string]string{"2025-03": costs(row)})
		got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 1}))
		checkContains(t, got, "| 100.00 EUR | 100.0% | 2.00 EUR | ? | 250.50 Mbps |")
	}
}

func TestCostErrorsTruncated(t *testing.T) {
	long := strings.Repeat("x", 5000)
	march := costs(cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "1", "1"))
	failing := transport(func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.String(), "2025-03") {
			return 200, march
		}
		return 403, long
	})
	res, err := failing.call(t, t.Context(), "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 12})
	if err != nil {
		t.Fatal(err)
	}
	got := text(t, res)
	if len(got) > 11*400+3000 {
		t.Errorf("result is %d long", len(got))
	}
	checkContains(t, got, "Warning: failed to get costs of 2024-04: API error 403: xxx", "xxx... (the user may lack access")
}

func TestTransitCostChangeFromCredit(t *testing.T) {
	for before, want := range map[string]string{"-100": "n/a", "0": "n/a", "100": "-50.0%"} {
		f := costServer(map[string]string{
			"2025-03": costs(cost("2025-03", "Alpha", "A1", "transit", "AMS", "EUR", "50", "1")),
			"2025-02": costs(cost("2025-02", "Alpha", "A1", "transit", "AMS", "EUR", before, "1")),
		})
		got := text(t, f.call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "trend_months": 2}))
		checkContains(t, got, "| 2025-03 | 50.00 EUR | "+want+" |", "| 50.00 EUR | 100.0% | "+want+" |")
	}
}

// TestNoMatchingCostsIncomplete checks that failed months are reported if no
// other has matching costs.
func TestNoMatchingCostsIncomplete(t *testing.T) {
	got := text(t, costsOf2025().call(t, "kentik_transit_cost", map[string]any{"month": "2025-03", "provider": "nope"}))
	checkContains(t, got, "No costs from 2025-01 to 2025-03 match", "Warning: failed to get costs of 2025-01")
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
		{"group_by": "interface"}, {"limit": 0}, {"limit": 201}, {"provider": true}, {"site": []string{"AMS"}},
	} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_transit_cost", args); !res.IsError || len(f.requests) != 0 {
			t.Errorf("%v accepted: %v, %s", args, f.requests, text(t, res))
		}
	}
}

func TestListCostProviders(t *testing.T) {
	var providers []string
	for i := range 60 {
		providers = append(providers, fmt.Sprintf(`{"id":"%d","name":"Provider %d"}`, i, i))
	}
	providers = append(providers, `{"id":"99","name":"Edge|Transit"}`, `{}`)
	f := &fakeKentik{responses: map[string]string{costProvidersURL: `{"providers":[` + strings.Join(providers, ",") + `],"invalidCount":1}`}}
	got := text(t, f.call(t, "kentik_list_cost_providers", nil))
	checkContains(t, got, "## Cost Providers (62)", "| 0 | Provider 0 |", "| 49 | Provider 49 |", "12 more are not shown", "could not return 1 cost providers")
	checkAbsent(t, got, "Provider 50", "{")

	got = text(t, f.call(t, "kentik_list_cost_providers", map[string]any{"search": "TRANSIT", "limit": 200}))
	checkContains(t, got, "## Cost Providers (1)", `| 99 | Edge\|Transit |`)
	checkAbsent(t, got, "Provider 0", "not shown")

	got = text(t, f.call(t, "kentik_list_cost_providers", map[string]any{"limit": 200}))
	checkContains(t, got, "| 59 | Provider 59 |", "| ? | (no name) |")
	checkContains(t, text(t, f.call(t, "kentik_list_cost_providers", map[string]any{"search": "nope"})), "None of the 62 cost providers match")

	f = &fakeKentik{responses: map[string]string{costProvidersURL: `{}`}}
	checkContains(t, text(t, f.call(t, "kentik_list_cost_providers", nil)), "No providers are configured")

	for _, args := range []map[string]any{{"limit": 0}, {"limit": 201}, {"search": true}} {
		f := &fakeKentik{}
		if res := f.call(t, "kentik_list_cost_providers", args); !res.IsError || len(f.requests) != 0 {
			t.Errorf("%v accepted", args)
		}
	}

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
