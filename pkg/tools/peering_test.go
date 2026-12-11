package tools_test

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const (
	kmiURL      = "POST " + grpcHost + "/kmi/v202212/market/planet$earth"
	kmiRankURL  = kmiURL + "/rankings/customer_base/ip/v4"
	bgpDevices  = `{"devices":[{"id":"1","deviceName":"edge1","deviceStatus":"V","deviceBgpNeighborAsn":"64500"},{"id":"2","deviceName":"old1","deviceStatus":"D","deviceBgpNeighborAsn":"64501"}]}`
	peeringTool = "kentik_peering_candidates"
)

// asRow is a row for an AS, and for a connectivity type unless that is empty.
func asRow(dir string, asn uint32, connectType string, bps float64) map[string]any {
	name := fmt.Sprintf("Net|%d,US (%d)", asn, asn)
	r := map[string]any{"i_" + dir + "_as_name": name, "key": name, "avg_bits_per_sec": bps}
	if connectType != "" {
		r["i_"+dir+"_connect_type_name"] = connectType
		r["key"] = name + " ---- " + connectType
	}
	return r
}

func totalRow(src, dst string, bps float64) map[string]any {
	return map[string]any{"key": src + " ---- " + dst, "i_src_connect_type_name": src, "i_dst_connect_type_name": dst, "avg_bits_per_sec": bps}
}

// peeringServer answers the requests for peering candidates.
func peeringServer() *flowServer {
	return &flowServer{
		fakeKentik: fakeKentik{responses: map[string]string{
			kmiRankURL:                    `{"rankings":[{"asn":64502,"rank":7}]}`,
			kmiURL + "/network/64500/all": `{"asnDetails":{"asn":64500,"customers":[],"providers":[{"asn":64504}],"peers":[]}}`,
			kmiURL + "/network/64502/all": `{"asnDetails":{"asn":64502,"countryName":"Exam|ple","customers":[],"providers":[
				{"asn":64600,"name":"Small","score":1},{"asn":64601,"name":"Big","score":9}],"peers":[{"asn":64500}]}}`,
			kmiURL + "/network/64503/all": `{"asnDetails":null}`,
		}},
		rows: peeringRows,
	}
}

func peeringRows(q map[string]any) []map[string]any {
	dims := fmt.Sprint(q["dimension"])
	switch dims {
	case "[i_src_connect_type_name i_dst_connect_type_name]":
		return []map[string]any{totalRow("transit", "none", 9e9), totalRow("none", "transit", 9e9), totalRow("transit", "transit", 1e9)}
	case "[AS_src]":
		return []map[string]any{asRow("src", 64502, "", 3e9), asRow("src", 64503, "", 4e9), asRow("src", 0, "", 1e9),
			asRow("src", 64512, "", 1e9), asRow("src", 4200000000, "", 1e9), asRow("src", 64500, "", 5e8), {"key": "strange", "avg_bits_per_sec": 1e9}}
	case "[AS_dst]":
		return []map[string]any{asRow("dst", 64502, "", 2e9), asRow("dst", 64504, "", 1e9)}
	case "[AS_src i_src_connect_type_name]":
		// 64504 was not in the top inbound ones.
		return []map[string]any{asRow("src", 64502, "transit", 3e9), asRow("src", 64502, "ix", 4e9), asRow("src", 64502, "paid_pni", 5e8), asRow("src", 64504, "transit", 1e8)}
	case "[AS_dst i_dst_connect_type_name]":
		return []map[string]any{asRow("dst", 64502, "free_pni", 5e8), asRow("dst", 64502, "transit", 2e9), asRow("dst", 64504, "transit", 1e9)}
	}
	panic(dims)
}

func TestPeeringCandidates(t *testing.T) {
	s := peeringServer()
	res := s.callFlow(t, peeringTool, map[string]any{"own_asns": "AS64500, 64501"})
	got := text(t, res)
	if res.IsError {
		t.Fatal(got)
	}
	checkContains(t, got, "## Peering Candidates",
		"Total transit traffic: 20.00 Gbps (10.00 Gbps in, 10.00 Gbps out)",
		`| 1 | AS64502 Net\|64502,US | 3.00 Gbps | 2.00 Gbps | 5.00 Gbps | 25.00% | 1.5:1 | 5.00 Gbps | 50.0% | your peer, partly reached over peering |`,
		`| 2 | AS64503 Net\|64503,US | 4.00 Gbps | 0.00 bps | 4.00 Gbps | 20.00% | in only | 0.00 bps | 0.0% |  |`,
		`| 3 | AS64504 Net\|64504,US | 100.00 Mbps | 1.00 Gbps | 1.10 Gbps | 5.50% | 1:10.0 | 0.00 bps | 0.0% | your provider |`,
		"3 networks below: 10.10 Gbps (50.5%)",
		"unknown, private or reserved: 4.00 Gbps (20.0%)",
		"your own network: 500.00 Mbps (2.5%)",
		`| AS64502 Net\|64502,US | Exam\|ple | 7 | 0 | 1 | AS64601 Big, AS64600 Small |`,
		"not known to KMI",
	)
	// 64504 is not known to KMI either: that is a 404.
	checkContains(t, got, "does not prove")
	checkAbsent(t, got, "already peering", "Note:", "AS64512", "AS4200000000", "AS0 ")

	if len(s.queries) != 5 {
		t.Fatalf("%d queries", len(s.queries))
	}
	for i, want := range []struct {
		dims    string
		filters []string
	}{
		{"", []string{"i_src_connect_type_name", "transit", "i_dst_connect_type_name", "transit"}},
		{"AS_src", []string{"i_src_connect_type_name", "transit"}},
		{"AS_dst", []string{"i_dst_connect_type_name", "transit"}},
		{"", []string{"i_src_connect_type_name", "transit", "i_src_connect_type_name", "free_pni", "i_src_connect_type_name", "paid_pni", "i_src_connect_type_name", "ix", "src_as", "64502", "src_as", "64503", "src_as", "64504"}},
		{"", []string{"i_dst_connect_type_name", "transit", "i_dst_connect_type_name", "free_pni", "i_dst_connect_type_name", "paid_pni", "i_dst_connect_type_name", "ix", "dst_as", "64502", "dst_as", "64503", "dst_as", "64504"}},
	} {
		q := s.queries[i]
		filters := q["filters_obj"].(map[string]any)
		var got []string
		for _, g := range filters["filterGroups"].([]any) {
			g := g.(map[string]any)
			if g["connector"] != "Any" || g["not"] != false {
				t.Errorf("query %d: group %v", i, g)
			}
			for _, f := range g["filters"].([]any) {
				f := f.(map[string]any)
				if f["operator"] != "=" {
					t.Errorf("query %d: filter %v", i, f)
				}
				got = append(got, f["filterField"].(string), f["filterValue"].(string))
			}
		}
		if !slices.Equal(got, want.filters) || filters["connector"] != "All" {
			t.Errorf("query %d: filters %v", i, got)
		}
		if want.dims != "" && dimension(q) != want.dims {
			t.Errorf("query %d: dimension %v", i, q["dimension"])
		}
		if q["metric"] != "bytes" || q["depth"] != 250.0 || q["topx"] != 40.0 || q["device_name"] != "edge1,core1" ||
			q["starting_time"] != s.queries[0]["starting_time"] || q["lookback_seconds"] != 0.0 {
			t.Errorf("query %d: %v", i, q)
		}
	}
	if i := slices.Index(s.requests, kmiRankURL); i < 0 || s.bodies[i] != `{"limit":600}` {
		t.Errorf("ranking requests: %v %v", s.requests, s.bodies)
	}
}

func TestPeeringWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // starts at 2000-01-01 00:00 UTC
		time.Sleep(30 * time.Second)
		s := peeringServer()
		got := text(t, s.callFlow(t, peeringTool, map[string]any{"lookback_seconds": 7230}))
		checkContains(t, got, "1999-12-31 21:55 to 1999-12-31 23:55 UTC")
		for _, q := range s.queries {
			if q["starting_time"] != "1999-12-31 21:55:00" || q["ending_time"] != "1999-12-31 23:55:00" {
				t.Errorf("window %v to %v", q["starting_time"], q["ending_time"])
			}
		}
	})
}

func TestPeeringLimit(t *testing.T) {
	s := peeringServer()
	got := text(t, s.callFlow(t, peeringTool, map[string]any{"limit": 1, "own_asns": 64500}))
	checkContains(t, got, "AS64502", "2 networks with less traffic are not shown")
	checkAbsent(t, got, "AS64503", "AS64504")

	// Only as many networks as there can be rows are known.
	s = peeringServer()
	s.rows = func(q map[string]any) []map[string]any {
		if fmt.Sprint(q["dimension"]) != "[AS_src]" {
			return peeringRows(q)
		}
		var rows []map[string]any
		for i := range 250 {
			rows = append(rows, asRow("src", uint32(1000+i), "", 1e6))
		}
		return rows
	}
	checkContains(t, text(t, s.callFlow(t, peeringTool, nil)), "Only the top 250 networks")
}

func TestPeeringOwnASNs(t *testing.T) {
	s := peeringServer()
	got := text(t, s.callFlow(t, peeringTool, nil))
	checkContains(t, got, "AS64500", "your own is not known") // no ASNs in devicesJSON

	s = peeringServer()
	count := 0
	f := transport(func(r *http.Request) (int, string) {
		if r.Method == "GET" {
			count++
			return 200, bgpDevices
		}
		resp, err := s.RoundTrip(r)
		if err != nil {
			t.Error(err)
		}
		b := new(strings.Builder)
		_, _ = io.Copy(b, resp.Body)
		return resp.StatusCode, b.String()
	})
	res, err := f.call(t, t.Context(), peeringTool, nil)
	if err != nil {
		t.Fatal(err)
	}
	got = text(t, res)
	checkContains(t, got, "your own network: 500.00 Mbps", "your provider")
	checkAbsent(t, got, "Note:")
	if count != 2 {
		t.Errorf("%d device requests", count)
	}
}

// TestPeeringWithoutKMI checks that KMI is optional.
func TestPeeringWithoutKMI(t *testing.T) {
	s := peeringServer()
	s.responses = nil
	res := s.callFlow(t, peeringTool, map[string]any{"own_asns": "64500"})
	got := text(t, res)
	if res.IsError {
		t.Error(got)
	}
	checkContains(t, got, "| 1 | AS64502", "Kentik Market Intelligence is not or only partly available", "API error 404")
	checkAbsent(t, got, "### Market")
	if kmi := kmiRequests(s); len(kmi) != 1 {
		t.Errorf("requests after a failure: %v", kmi)
	}

	// A malformed response later keeps what is known.
	s = peeringServer()
	s.responses[kmiURL+"/network/64503/all"] = `[]`
	got = text(t, s.callFlow(t, peeringTool, map[string]any{"own_asns": "64500"}))
	checkContains(t, got, "| 7 | 0 | 1 |", "your provider", "partly available", "| AS64504 Net\\|64504,US | ? | ? | ? | ? | ? |")

	s = peeringServer()
	got = text(t, s.callFlow(t, peeringTool, map[string]any{"own_asns": "64500", "market_intelligence": false}))
	checkAbsent(t, got, "Market", "Note:")
	if kmi := kmiRequests(s); len(kmi) != 0 {
		t.Errorf("requests: %v", kmi)
	}

	// Missing fields are unknown, not zero.
	s = peeringServer()
	s.responses[kmiRankURL] = `{}`
	s.responses[kmiURL+"/network/64502/all"] = `{"asnDetails":{"asn":64502}}`
	got = text(t, s.callFlow(t, peeringTool, map[string]any{"own_asns": "64500"}))
	checkContains(t, got, "| AS64502 Net\\|64502,US | ? | ? | ? | ? | ? |")
}

func kmiRequests(s *flowServer) (kmi []string) {
	for _, r := range s.requests {
		if strings.Contains(r, "/kmi/") {
			kmi = append(kmi, r)
		}
	}
	return kmi
}

func TestPeeringNoTransit(t *testing.T) {
	s := newFlowServer()
	got := text(t, s.callFlow(t, peeringTool, nil))
	checkContains(t, got, "no traffic over transit", "not classified")
	if len(s.queries) != 1 {
		t.Errorf("%d queries", len(s.queries))
	}

	// Traffic in one direction only is suspicious.
	s = peeringServer()
	s.rows = func(q map[string]any) []map[string]any {
		switch dims := fmt.Sprint(q["dimension"]); {
		case strings.HasPrefix(dims, "[i_src"):
			return []map[string]any{totalRow("transit", "none", 9e9)}
		case strings.HasPrefix(dims, "[AS_dst"):
			return nil
		}
		return peeringRows(q)
	}
	checkContains(t, text(t, s.callFlow(t, peeringTool, nil)), "There is no outbound transit traffic")
}

func TestPeeringErrors(t *testing.T) {
	for _, args := range []map[string]any{
		{"limit": 0}, {"limit": 51}, {"limit": "x"}, {"lookback_seconds": 60}, {"lookback_seconds": 1e9},
		{"own_asns": "x"}, {"own_asns": "0"}, {"own_asns": "4294967296"}, {"own_asns": "64500,"}, {"own_asns": true}, {"market_intelligence": "perhaps"},
	} {
		s := peeringServer()
		if res := s.callFlow(t, peeringTool, args); !res.IsError || len(s.requests)+len(s.queries) > 0 {
			t.Errorf("%v: %d requests: %s", args, len(s.requests)+len(s.queries), text(t, res))
		}
	}

	// Any failed flow query fails the call, as the result would be wrong.
	for n := range 5 {
		queries := 0
		s := peeringServer()
		f := transport(func(r *http.Request) (int, string) {
			if r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/topXdata") {
				if queries++; queries == n+1 {
					return 200, `{"error":"overloaded"}`
				}
			}
			if r.Method == "GET" {
				return 200, bgpDevices
			}
			resp, _ := s.RoundTrip(r)
			b := new(strings.Builder)
			_, _ = io.Copy(b, resp.Body)
			return resp.StatusCode, b.String()
		})
		res, err := f.call(t, t.Context(), peeringTool, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError || !strings.Contains(text(t, res), "overloaded") {
			t.Errorf("failure of query %d hidden: %s", n, text(t, res))
		}
	}

	s := peeringServer()
	s.rows = func(map[string]any) []map[string]any { return []map[string]any{{"key": "x", "avg_bits_per_sec": 1e9}} }
	if res := s.callFlow(t, peeringTool, nil); !res.IsError {
		t.Errorf("unexpected rows: %s", text(t, res))
	}
}

// TestPeeringContext checks that only the devices of a context apply.
func TestPeeringContext(t *testing.T) {
	tempHome(t)
	saveContext(t, map[string]any{"name": "c", "site_name": "ams", "dst_connect_type": "ix", "port": 443})
	s := peeringServer()
	got := text(t, s.callFlow(t, peeringTool, map[string]any{"context_name": "c"}))
	checkContains(t, got, "filters of context 'c' were not applied")
	for _, q := range s.queries {
		if q["device_name"] != "edge1" {
			t.Errorf("devices %v", q["device_name"])
		}
		checkAbsent(t, fmt.Sprint(q["filters_obj"]), "443")
	}
	if fmt.Sprint(s.queries[1]["filters_obj"]) == "" || strings.Contains(fmt.Sprint(s.queries[1]["filters_obj"]), "ix") {
		t.Errorf("filters of the context: %v", s.queries[1]["filters_obj"])
	}
}

// peeringExtras calls the tool, with other responses for anything but flow
// queries and the devices to query.
func peeringExtras(t *testing.T, args map[string]any, extra func(r *http.Request, s *flowServer) (int, string)) (string, *flowServer) {
	t.Helper()
	s := peeringServer()
	listed := false
	f := transport(func(r *http.Request) (int, string) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/topXdata"):
			resp, err := s.RoundTrip(r)
			if err != nil {
				t.Error(err)
				return 500, ""
			}
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		case r.Method == "GET" && !listed:
			listed = true
			return 200, bgpDevices
		}
		return extra(r, s)
	})
	res, err := f.call(t, t.Context(), peeringTool, args)
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		t.Fatal(text(t, res))
	}
	return text(t, res), s
}

func TestPeeringPrivateOwnASN(t *testing.T) {
	got, _ := peeringExtras(t, map[string]any{"market_intelligence": false}, func(*http.Request, *flowServer) (int, string) {
		return 200, strings.ReplaceAll(bgpDevices, "64500", "64512")
	})
	checkContains(t, got, "your own is not known", "your own network: 1.00 Gbps", "reserved: 3.00 Gbps")
}

// TestPeeringSlowExtras checks that the ranking does not wait for long for
// requests that it does not need.
func TestPeeringSlowExtras(t *testing.T) {
	for name, extra := range map[string]func(r *http.Request, s *flowServer) (int, string){
		"hanging": func(r *http.Request, s *flowServer) (int, string) {
			<-r.Context().Done()
			return 500, "late"
		},
		"rate limited": func(*http.Request, *flowServer) (int, string) { return 429, "slow down" },
	} {
		for _, args := range []map[string]any{nil, {"own_asns": "64500"}} {
			t.Run(name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					start := time.Now()
					got, s := peeringExtras(t, args, func(r *http.Request, s *flowServer) (int, string) {
						if len(s.queries) != 5 {
							t.Errorf("%s %s after %d flow queries", r.Method, r.URL, len(s.queries))
						}
						return extra(r, s)
					})
					checkContains(t, got, "| 1 | AS64502", "Intelligence is not or only partly available")
					if args == nil {
						checkContains(t, got, "Your ASNs could not be determined")
					}
					if d := time.Since(start); d > 20*time.Second || len(s.queries) != 5 {
						t.Errorf("%d queries in %v", len(s.queries), d)
					}
				})
			})
		}
	}
}

func TestPeeringManyOwnASNs(t *testing.T) {
	s := peeringServer()
	got := text(t, s.callFlow(t, peeringTool, map[string]any{"own_asns": "64496,64497,64498,64499,64500,64505,64506"}))
	checkContains(t, got, "your provider", "Relationships of your AS64505, AS64506 were only checked")
}

// TestPeeringPool checks that a network that is missing in one direction at
// first is not cut off because of that.
func TestPeeringPool(t *testing.T) {
	s := peeringServer()
	s.rows = func(q map[string]any) []map[string]any {
		switch fmt.Sprint(q["dimension"]) {
		case "[AS_src]":
			return []map[string]any{asRow("src", 64502, "", 3e9), asRow("src", 64503, "", 2e9)}
		case "[AS_dst]":
			return nil
		case "[AS_src i_src_connect_type_name]":
			return []map[string]any{asRow("src", 64502, "transit", 3e9), asRow("src", 64503, "transit", 2e9)}
		case "[AS_dst i_dst_connect_type_name]":
			return []map[string]any{asRow("dst", 64503, "transit", 2e9)}
		}
		return peeringRows(q)
	}
	got := text(t, s.callFlow(t, peeringTool, map[string]any{"limit": 1, "own_asns": "64500"}))
	checkContains(t, got, "| 1 | AS64503 Net\\|64503,US | 2.00 Gbps | 2.00 Gbps | 4.00 Gbps", "1 networks with less traffic")
	checkAbsent(t, got, "AS64502")

	// The results must not be cut off at 250 rows.
	s = peeringServer()
	s.rows = func(q map[string]any) []map[string]any {
		if fmt.Sprint(q["dimension"]) != "[AS_src]" {
			return peeringRows(q)
		}
		var rows []map[string]any
		for i := range 100 {
			rows = append(rows, asRow("src", uint32(1000+i), "", 1e6))
		}
		return rows
	}
	s.callFlow(t, peeringTool, map[string]any{"own_asns": "64500"})
	groups := s.queries[3]["filters_obj"].(map[string]any)["filterGroups"].([]any)
	types, asns := groups[0].(map[string]any)["filters"].([]any), groups[1].(map[string]any)["filters"].([]any)
	if n := len(types) * len(asns); n > 250 || len(asns) <= 50 {
		t.Errorf("%d types, %d networks", len(types), len(asns))
	}
}
