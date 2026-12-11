package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const (
	maxPeeringCandidates = 50
	// peeringPool is how many networks to get all traffic of, before the list
	// is cut to the requested number. Times the number of connectivity types
	// that are looked at, it must not exceed maxDepth, so that no row is cut
	// off.
	peeringPool = 62

	// peeringExtrasTimeout limits the time for requests that the ranking does
	// not depend on, as it would be lost if the MCP client gives up.
	peeringExtrasTimeout = 20 * time.Second

	// Kentik Market Intelligence (KMI) on the global market
	kmiMarketPath = "/kmi/v202212/market/planet$earth"
	// kmiRankings is how many networks to get the rank of.
	kmiRankings = 600
	// kmiDetails is how many candidates to look up in KMI.
	kmiDetails = 5
	// kmiOwn is how many of the own ASNs to look up in KMI.
	kmiOwn = 5
)

// peeringTypes are the connectivity types that count as peering.
var peeringTypes = []string{"free_pni", "paid_pni", "ix"}

func registerPeeringTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_peering_candidates",
		mcp.WithDescription("Find networks worth peering with: rank ASNs by the traffic exchanged with them over transit, in both directions. Shows their share of all transit traffic, the in/out ratio, and how much of their traffic already goes over peering, directly or via another peer. Adds the rank, upstreams and relationship of the top networks from Kentik Market Intelligence. Needs interfaces to be classified as transit in Kentik."),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Time range in seconds, from 3600 to 2678400 (31 days). Default: 86400 (1 day)"),
		),
		mcp.WithNumber("limit",
			mcp.Description(fmt.Sprintf("Number of networks to show, up to %d. Default: 15", maxPeeringCandidates)),
		),
		mcp.WithString("own_asns",
			mcp.Description("Comma-separated ASNs of your own network, which are no candidates. Default: the ASNs that the devices have for BGP in Kentik"),
		),
		mcp.WithBoolean("market_intelligence",
			mcp.Description("Look up the top networks in Kentik Market Intelligence. Default: true"),
		),
		withContextName(),
		mcp.WithString("device_name", mcp.Description("Comma-delimited list of device names to query. Default: all active devices.")),
		mcp.WithString("site_name", mcp.Description("Auto-resolve devices by site name. Overrides device_name.")),
		mcp.WithString("device_label", mcp.Description("Auto-resolve devices by label. Overrides device_name.")),
	), makePeeringCandidatesHandler(client))
}

func makePeeringCandidatesHandler(client *kentik.Client) server.ToolHandlerFunc {
	// The filters of a context do not apply, as those by connectivity type or
	// AS would contradict the ones here, and leave no or misleading traffic.
	return withContext(contextDevices, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		p, err := newPeeringReport(client, request)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return withRequestedDevices(client, func(ctx context.Context, _ mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
			p.devices = devices
			text, err := p.run(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return mcp.NewToolResultText(text), nil
		})(ctx, request)
	})
}

// direction describes how to query traffic in one direction. Both the AS and
// the interface are those on the far side: inbound traffic comes from a source
// AS into an input interface, outbound traffic leaves through an output
// interface to a destination AS. Every flow thus counts only at the router
// where it enters or leaves the network.
type direction struct {
	asDimension, asName, asFilter, connectType string
}

var (
	inbound  = direction{"AS_src", "i_src_as_name", "src_as", "i_src_connect_type_name"}
	outbound = direction{"AS_dst", "i_dst_as_name", "dst_as", "i_dst_connect_type_name"}
)

// peeringCandidate is a network with its average traffic in bits per second.
type peeringCandidate struct {
	asn              uint32
	name             string
	in, out          float64 // over transit
	peerIn, peerOut  float64 // over peering
	relations        map[string]bool
	details          *kmiNetwork
	detailsRequested bool
}

func (c *peeringCandidate) transit() float64 { return c.in + c.out }
func (c *peeringCandidate) peering() float64 { return c.peerIn + c.peerOut }

func (c *peeringCandidate) label() string {
	// Names are like "Example,US (64500)".
	if name := strings.TrimSpace(strings.TrimSuffix(c.name, fmt.Sprintf("(%d)", c.asn))); name != "" {
		return fmt.Sprintf("AS%d %s", c.asn, truncate(name, 50))
	}
	return fmt.Sprintf("AS%d", c.asn)
}

// byTransit sorts candidates by traffic over transit, the most first.
func byTransit(a, b *peeringCandidate) int {
	return cmp.Or(cmp.Compare(b.transit(), a.transit()), cmp.Compare(a.asn, b.asn))
}

type peeringReport struct {
	client   *kentik.Client
	devices  string
	lookback time.Duration
	limit    int
	ownASNs  map[uint32]bool
	kmi      bool

	start, end time.Time
	notes      []string
}

func newPeeringReport(client *kentik.Client, request mcp.CallToolRequest) (*peeringReport, error) {
	p := &peeringReport{client: client, ownASNs: make(map[uint32]bool)}
	lookback, err := optionalInt(request, "lookback_seconds", 86400, 3600, 31*86400)
	if err != nil {
		return nil, err
	}
	p.lookback = (time.Duration(lookback) * time.Second).Truncate(time.Minute)
	if p.limit, err = optionalInt(request, "limit", 15, 1, maxPeeringCandidates); err != nil {
		return nil, err
	}
	if p.kmi, err = optionalBool(request, "market_intelligence", true); err != nil {
		return nil, err
	}
	own, err := optionalFilter(request, "own_asns") // may be a number
	if err != nil {
		return nil, err
	}
	if own != "" {
		for _, s := range strings.Split(own, ",") {
			s = strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(s)), "AS")
			asn, err := strconv.ParseUint(s, 10, 32)
			if err != nil || asn == 0 {
				return nil, fmt.Errorf("own_asns must be AS numbers, like '64500,64501'")
			}
			p.ownASNs[uint32(asn)] = true
		}
	}
	return p, nil
}

func (p *peeringReport) note(format string, args ...any) {
	p.notes = append(p.notes, fmt.Sprintf(format, args...))
}

func (p *peeringReport) run(ctx context.Context) (string, error) {
	p.end = time.Now().Add(-ingestDelay).Truncate(time.Minute)
	p.start = p.end.Add(-p.lookback)

	totalIn, totalOut, err := p.transitTotals(ctx)
	if err != nil {
		return "", err
	}
	if totalIn+totalOut == 0 {
		return p.title() + "The devices have no traffic over transit in this time. This says nothing about peering if their interfaces to transit providers are not classified as \"transit\" in Kentik.\n", nil
	}

	networks := make(map[uint32]*peeringCandidate)
	full := false // if there may be more networks than in candidates
	var unknown, own float64
	for _, d := range []direction{inbound, outbound} {
		rows, err := p.query(ctx, []string{d.asDimension}, anyOf(d.connectType, "transit"))
		if err != nil {
			return "", err
		}
		full = full || len(rows) >= maxDepth
		for _, r := range rows {
			bps := r.float("avg_bits_per_sec")
			asn, name, ok := rowASN(r, d)
			if !ok {
				unknown += bps
				continue
			}
			if bps <= 0 {
				continue
			}
			c := networks[asn]
			if c == nil {
				c = &peeringCandidate{asn: asn, name: name, relations: make(map[string]bool)}
				networks[asn] = c
			}
			if d == inbound {
				c.in += bps
			} else {
				c.out += bps
			}
		}
	}
	var pool []*peeringCandidate
	for _, c := range slices.SortedFunc(maps.Values(networks), byTransit) {
		if len(pool) < peeringPool && publicASN(c.asn) && !p.ownASNs[c.asn] {
			pool = append(pool, c)
		}
	}
	if len(pool) > 0 {
		if err := p.addPeering(ctx, pool); err != nil {
			return "", err
		}
	}

	// Optional requests come last, so that they neither delay the queries nor
	// use up the time that these may wait for rate limits.
	extras, cancel := context.WithTimeout(ctx, peeringExtrasTimeout)
	defer cancel()
	if len(p.ownASNs) == 0 {
		p.findOwnASNs(extras)
	}
	hidden := 0
	for _, c := range networks {
		switch {
		case p.ownASNs[c.asn]:
			own += c.transit()
		case !publicASN(c.asn):
			unknown += c.transit()
		default:
			hidden++ // unless in top
		}
	}
	top := slices.DeleteFunc(pool, func(c *peeringCandidate) bool { return p.ownASNs[c.asn] })
	slices.SortFunc(top, byTransit)
	top = top[:min(p.limit, len(top))]
	hidden -= len(top)

	var ranks map[uint32]uint32
	if p.kmi && len(top) > 0 {
		ranks = p.addMarketIntelligence(extras, top)
	}

	total := totalIn + totalOut
	var sb strings.Builder
	sb.WriteString(p.title())
	fmt.Fprintf(&sb, "- Total transit traffic: %s (%s in, %s out)\n", formatBitsPerSec(total), formatBitsPerSec(totalIn), formatBitsPerSec(totalOut))
	shown := 0.0
	for _, c := range top {
		shown += c.transit()
	}
	fmt.Fprintf(&sb, "- The %d networks below: %s (%.1f%%)\n", len(top), formatBitsPerSec(shown), shown/total*100)
	if unknown > 0 {
		fmt.Fprintf(&sb, "- Left out, as their AS is unknown, private or reserved: %s (%.1f%%)\n", formatBitsPerSec(unknown), unknown/total*100)
	}
	if own > 0 {
		fmt.Fprintf(&sb, "- Left out, as it is your own network: %s (%.1f%%)\n", formatBitsPerSec(own), own/total*100)
	}
	sb.WriteString("\n")

	if len(top) == 0 {
		sb.WriteString("No network is a candidate.\n")
	} else {
		writeCandidates(&sb, top, total)
		if ranks != nil || slices.ContainsFunc(top, func(c *peeringCandidate) bool { return c.detailsRequested }) {
			writeMarketIntelligence(&sb, top, ranks)
		}
	}

	if hidden > 0 {
		p.note("%d networks with less traffic are not shown.", hidden)
	}
	if full {
		p.note("Only the top %d networks by traffic in each direction were considered.", maxDepth)
	}
	for _, d := range []struct {
		name  string
		total float64
	}{{"inbound", totalIn}, {"outbound", totalOut}} {
		if d.total == 0 {
			p.note("There is no %s transit traffic. Check that this is right, e.g. that flows are exported in both directions.", d.name)
		}
	}
	for _, n := range p.notes {
		fmt.Fprintf(&sb, "\nNote: %s\n", n)
	}
	return sb.String(), nil
}

func (p *peeringReport) title() string {
	const minutes = "2006-01-02 15:04"
	return fmt.Sprintf("## Peering Candidates\n\n%s to %s UTC, average traffic\n\n", p.start.UTC().Format(minutes), p.end.UTC().Format(minutes))
}

// filterGroup is a group of filters in a flow query.
type filterGroup map[string]interface{}

// anyOf returns a filter for any of the values.
func anyOf(field string, values ...string) filterGroup {
	var filters []map[string]interface{}
	for _, v := range values {
		filters = append(filters, map[string]interface{}{"filterField": field, "operator": "=", "filterValue": v})
	}
	return filterGroup{"connector": "Any", "filters": filters, "not": false}
}

// query runs a flow query that must match all filters.
func (p *peeringReport) query(ctx context.Context, dimensions []string, filters ...filterGroup) ([]flowRow, error) {
	// No filters come from the request.
	query, err := flowQuery(mcp.CallToolRequest{}, p.devices, "bytes", dimensions, maxDepth)
	if err != nil {
		return nil, err
	}
	query["filters_obj"] = map[string]interface{}{"connector": "All", "filterGroups": filters}
	setWindow(query, p.start, p.end)
	rows, err := topX(ctx, p.client, query)
	if err != nil {
		return nil, fmt.Errorf("query failed: %w", err)
	}
	return rows, nil
}

// transitTotals returns the traffic over transit in each direction. Traffic
// that both arrives and leaves over transit counts in both.
func (p *peeringReport) transitTotals(ctx context.Context) (in, out float64, err error) {
	either := filterGroup{"connector": "Any", "not": false, "filters": append(
		anyOf(inbound.connectType, "transit")["filters"].([]map[string]interface{}),
		anyOf(outbound.connectType, "transit")["filters"].([]map[string]interface{})...)}
	rows, err := p.query(ctx, []string{inbound.connectType, outbound.connectType}, either)
	if err != nil {
		return 0, 0, err
	}
	for _, r := range rows {
		bps := r.float("avg_bits_per_sec")
		isIn, isOut := r[inbound.connectType] == "transit", r[outbound.connectType] == "transit"
		if isIn {
			in += bps
		}
		if isOut {
			out += bps
		}
		if !isIn && !isOut {
			return 0, 0, fmt.Errorf("unexpected query result: not for transit: %.200s", r.key())
		}
	}
	return in, out, nil
}

// addPeering adds the traffic over peering. It also completes the traffic
// over transit of networks that are in the top ones of one direction only.
func (p *peeringReport) addPeering(ctx context.Context, candidates []*peeringCandidate) error {
	byASN := make(map[uint32]*peeringCandidate)
	var asns []string
	for _, c := range candidates {
		byASN[c.asn] = c
		asns = append(asns, strconv.FormatUint(uint64(c.asn), 10))
	}
	for _, d := range []direction{inbound, outbound} {
		rows, err := p.query(ctx, []string{d.asDimension, d.connectType},
			anyOf(d.connectType, append([]string{"transit"}, peeringTypes...)...), anyOf(d.asFilter, asns...))
		if err != nil {
			return err
		}
		for _, r := range rows {
			asn, _, ok := rowASN(r, d)
			c := byASN[asn]
			if !ok || c == nil {
				continue
			}
			bps := r.float("avg_bits_per_sec")
			transit, peering := &c.in, &c.peerIn
			if d == outbound {
				transit, peering = &c.out, &c.peerOut
			}
			switch connectType, _ := r[d.connectType].(string); {
			case connectType == "transit":
				if *transit == 0 {
					*transit = bps
				}
			case slices.Contains(peeringTypes, connectType):
				*peering += bps
			}
		}
	}
	return nil
}

var trailingASN = regexp.MustCompile(`\((\d+)\)\s*$`)

// rowASN returns the AS of a row and its name, which is like
// "Example,US (64500)".
func rowASN(r flowRow, d direction) (asn uint32, name string, ok bool) {
	name, ok = r[d.asName].(string)
	if !ok {
		name, _, _ = strings.Cut(r.key(), " ---- ")
	}
	m := trailingASN.FindStringSubmatch(name)
	if m == nil {
		return 0, "", false
	}
	n, err := strconv.ParseUint(m[1], 10, 32)
	return uint32(n), name, err == nil
}

// publicASN tells if asn can identify a network on the internet.
func publicASN(asn uint32) bool {
	switch {
	case asn == 0, asn == 23456: // unknown, or a placeholder for a 32-bit one
		return false
	case asn >= 64512 && asn <= 65535, asn >= 4200000000: // private or reserved
		return false
	}
	return true
}

// findOwnASNs gets the ASNs of the devices.
func (p *peeringReport) findOwnASNs(ctx context.Context) {
	const hint = "Traffic of your own network may be included. Set own_asns to leave it out."
	data, err := p.client.V6(ctx, "GET", devicesPath, nil)
	var resp struct {
		Devices []struct {
			Status string `json:"deviceStatus"`
			ASN    string `json:"deviceBgpNeighborAsn"`
		} `json:"devices"`
	}
	if err == nil {
		err = json.Unmarshal(data, &resp)
	}
	if err != nil {
		p.note("Your ASNs could not be determined: %s. %s", shortError(err), hint)
		return
	}
	for _, d := range resp.Devices {
		if asn, err := strconv.ParseUint(d.ASN, 10, 32); err == nil && asn != 0 && d.Status == "V" {
			p.ownASNs[uint32(asn)] = true
		}
	}
	if !slices.ContainsFunc(slices.Collect(maps.Keys(p.ownASNs)), publicASN) {
		p.note("The devices have no public ASN in Kentik, so your own is not known. %s", hint)
	}
}

func writeCandidates(sb *strings.Builder, candidates []*peeringCandidate, total float64) {
	sb.WriteString("| # | Network | Transit in | Transit out | Transit total | % of transit | In:out | Over peering | % over peering | Note |\n|---:|---|---:|---:|---:|---:|---:|---:|---:|---|\n")
	for i, c := range candidates {
		var notes []string
		for _, r := range slices.Sorted(maps.Keys(c.relations)) {
			notes = append(notes, "your "+r)
		}
		if c.peering() > 0 {
			notes = append(notes, "partly reached over peering")
		}
		fmt.Fprintf(sb, "| %d | %s | %s | %s | %s | %.2f%% | %s | %s | %.1f%% | %s |\n", i+1, c.label(),
			formatBitsPerSec(c.in), formatBitsPerSec(c.out), formatBitsPerSec(c.transit()), c.transit()/total*100, formatRatio(c.in, c.out),
			formatBitsPerSec(c.peering()), c.peering()/(c.peering()+c.transit())*100, strings.Join(notes, ", "))
	}
	sb.WriteString("\nNetworks are the origin or destination of the traffic, so peering with one of their upstreams may serve several of them. Traffic over peering (free_pni, paid_pni and ix) reaches a network directly or via another peer, so it does not prove that there is a peering with that network.\n")
}

// formatRatio formats the ratio of inbound to outbound traffic.
func formatRatio(in, out float64) string {
	switch {
	case in == 0 && out == 0:
		return "-"
	case out == 0:
		return "in only"
	case in == 0:
		return "out only"
	case in >= out:
		return fmt.Sprintf("%.1f:1", in/out)
	}
	return fmt.Sprintf("1:%.1f", out/in)
}

type kmiNeighbor struct {
	ASN   uint32 `json:"asn"`
	Name  string `json:"name"`
	Score uint32 `json:"score"`
}

// kmiNetwork is an AS in KMI.
type kmiNetwork struct {
	ASN       uint32        `json:"asn"`
	Country   string        `json:"countryName"`
	Customers []kmiNeighbor `json:"customers"`
	Providers []kmiNeighbor `json:"providers"`
	Peers     []kmiNeighbor `json:"peers"`
}

// addMarketIntelligence adds what KMI knows about candidates, and returns
// their ranks. These are nil if not available.
func (p *peeringReport) addMarketIntelligence(ctx context.Context, candidates []*peeringCandidate) map[uint32]uint32 {
	fail := func(err error) {
		p.note("Kentik Market Intelligence is not or only partly available, so the rank, relationships and upstreams are incomplete: %s", shortError(err))
	}

	var resp struct {
		Rankings []struct {
			ASN  uint32 `json:"asn"`
			Rank uint32 `json:"rank"`
		} `json:"rankings"`
	}
	data, err := p.client.V6(ctx, "POST", kmiMarketPath+"/rankings/customer_base/ip/v4", map[string]interface{}{"limit": kmiRankings})
	if err == nil {
		err = json.Unmarshal(data, &resp)
	}
	if err != nil {
		fail(err)
		return nil
	}
	var ranks map[uint32]uint32
	if len(resp.Rankings) > 0 {
		ranks = make(map[uint32]uint32)
		for _, r := range resp.Rankings {
			ranks[r.ASN] = r.Rank
		}
	}

	// The relationships of the own network are those with all candidates.
	own := slices.Sorted(maps.Keys(p.ownASNs))
	own = slices.DeleteFunc(own, func(asn uint32) bool { return !publicASN(asn) })
	if len(own) > kmiOwn {
		var skipped []string
		for _, asn := range own[kmiOwn:] {
			skipped = append(skipped, fmt.Sprintf("AS%d", asn))
		}
		p.note("Relationships of your %s were only checked for the networks under market intelligence.", strings.Join(skipped, ", "))
	}
	for _, asn := range own[:min(kmiOwn, len(own))] {
		n, err := p.kmiNetwork(ctx, asn)
		if err != nil {
			fail(err)
			return ranks
		}
		if n == nil {
			continue
		}
		for _, r := range []struct {
			name      string
			neighbors []kmiNeighbor
		}{{"customer", n.Customers}, {"provider", n.Providers}, {"peer", n.Peers}} {
			for _, c := range candidates {
				if slices.ContainsFunc(r.neighbors, func(n kmiNeighbor) bool { return n.ASN == c.asn }) {
					c.relations[r.name] = true
				}
			}
		}
	}

	for _, c := range candidates[:min(kmiDetails, len(candidates))] {
		n, err := p.kmiNetwork(ctx, c.asn)
		if err != nil {
			fail(err)
			return ranks
		}
		c.detailsRequested, c.details = true, n
		if n == nil {
			continue
		}
		for _, r := range []struct {
			name      string // of the candidate for the own network
			neighbors []kmiNeighbor
		}{{"provider", n.Customers}, {"customer", n.Providers}, {"peer", n.Peers}} {
			if slices.ContainsFunc(r.neighbors, func(n kmiNeighbor) bool { return p.ownASNs[n.ASN] }) {
				c.relations[r.name] = true
			}
		}
	}
	return ranks
}

// kmiNetwork gets an AS from KMI. It is nil if KMI does not know it.
func (p *peeringReport) kmiNetwork(ctx context.Context, asn uint32) (*kmiNetwork, error) {
	data, err := p.client.V6(ctx, "POST", fmt.Sprintf("%s/network/%d/all", kmiMarketPath, asn), map[string]interface{}{"ip": "v4"})
	if err != nil {
		if strings.Contains(err.Error(), "API error 404") {
			return nil, nil
		}
		return nil, err
	}
	var resp struct {
		Details *kmiNetwork `json:"asnDetails"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, fmt.Errorf("parse KMI details: %w", err)
	}
	if d := resp.Details; d == nil || d.ASN == 0 && d.Country == "" && len(d.Customers)+len(d.Providers)+len(d.Peers) == 0 {
		return nil, nil
	}
	return resp.Details, nil
}

func writeMarketIntelligence(sb *strings.Builder, candidates []*peeringCandidate, ranks map[uint32]uint32) {
	fmt.Fprintf(sb, "\n### Market intelligence\n\nFrom global IPv4 routing. The rank is by customer base: the networks with the best ones are large transit providers, which rarely peer freely.\n\n")
	sb.WriteString("| Network | Country | Rank | Customers | Peers | Upstream providers |\n|---|---|---:|---:|---:|---|\n")
	for _, c := range candidates[:min(kmiDetails, len(candidates))] {
		rank := "?"
		if r := ranks[c.asn]; r > 0 {
			rank = strconv.FormatUint(uint64(r), 10)
		} else if _, ok := ranks[c.asn]; !ok && len(ranks) >= kmiRankings {
			rank = fmt.Sprintf("> %d", kmiRankings)
		}
		country, customers, peers, upstreams := "?", "?", "?", "?"
		if n := c.details; n != nil {
			country = cmp.Or(tableCell(n.Country), "?")
			customers, peers = countNeighbors(n.Customers), countNeighbors(n.Peers)
			upstreams = formatUpstreams(n.Providers)
		} else if c.detailsRequested {
			upstreams = "not known to KMI"
		}
		fmt.Fprintf(sb, "| %s | %s | %s | %s | %s | %s |\n", c.label(), country, rank, customers, peers, upstreams)
	}
}

// countNeighbors returns the number of neighbors, unless they are missing.
func countNeighbors(neighbors []kmiNeighbor) string {
	if neighbors == nil {
		return "?"
	}
	return strconv.Itoa(len(neighbors))
}

func formatUpstreams(providers []kmiNeighbor) string {
	const limit = 4
	if providers == nil {
		return "?"
	}
	if len(providers) == 0 {
		return "none"
	}
	providers = slices.SortedStableFunc(slices.Values(providers), func(a, b kmiNeighbor) int { return cmp.Compare(b.Score, a.Score) })
	var names []string
	for _, n := range providers[:min(limit, len(providers))] {
		names = append(names, strings.TrimSpace(fmt.Sprintf("AS%d %s", n.ASN, truncate(n.Name, 30))))
	}
	s := strings.Join(names, ", ")
	if n := len(providers) - limit; n > 0 {
		s += fmt.Sprintf(" and %d more", n)
	}
	return s
}

// shortError formats an error on a single line.
func shortError(err error) string { return truncate(err.Error(), 300) }
