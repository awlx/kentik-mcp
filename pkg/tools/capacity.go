package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const capacityPlanPath = "/capacity_plan/v202212/capacity_plan"

func registerCapacityPlanTools(s *server.MCPServer, client *kentik.Client) {
	capacityPlan := mcp.NewTool("kentik_capacity_plan",
		withContextName(),
		mcp.WithDescription("Find links that approach capacity. Shows the utilization of each interface as a percentage of its speed, in both directions, with the busiest first. Works without capacity plans in Kentik; for those, see kentik_list_capacity_plans."),
		mcp.WithString("device_name",
			mcp.Description("Comma-delimited device names."),
		),
		mcp.WithString("device_label",
			mcp.Description("Auto-resolve devices by label."),
		),
		mcp.WithString("site_name",
			mcp.Description("Auto-resolve devices by site."),
		),
		mcp.WithString("interface_description_filter",
			mcp.Description("Filter by interface name or description substring. E.g. 'pni', 'transit', 'uplink'."),
		),
		mcp.WithNumber("lookback_seconds",
			mcp.Description("Time range. Default: 3600"),
		),
		mcp.WithNumber("utilization_threshold",
			mcp.Description("Only show interfaces with at least this utilization % in either direction. Default: 0 (show all)"),
		),
		mcp.WithString("utilization_basis",
			mcp.Description("Traffic to calculate the utilization from: p95 (default), avg or max"),
		),
	)
	s.AddTool(capacityPlan, makeCapacityPlanHandler(client))

	s.AddTool(mcp.NewTool("kentik_list_capacity_plans",
		mcp.WithDescription("List the capacity plans configured in Kentik, with their status, and how many interfaces are healthy, at warning or critical."),
	), makeListCapacityPlansHandler(client))

	s.AddTool(mcp.NewTool("kentik_get_capacity_plan",
		mcp.WithDescription("Get a capacity plan configured in Kentik, with the utilization and the projected runout date of each interface."),
		mcp.WithString("plan_id", mcp.Required(), mcp.Description("The ID of the capacity plan")),
	), makeGetCapacityPlanHandler(client))
}

func makeListCapacityPlansHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		data, err := client.V6(ctx, "GET", capacityPlanPath+"/summary", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list capacity plans: %v", err)), nil
		}
		return listResult(data, "capacity plans"), nil
	}
}

func makeGetCapacityPlanHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		id, err := requireID(request, "plan_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if id == "summary" {
			return mcp.NewToolResultError(`argument "plan_id" is not a valid ID`), nil
		}
		data, err := client.V6(ctx, "GET", capacityPlanPath+"/"+url.PathEscape(id), nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get capacity plan: %v", err)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}

func makeCapacityPlanHandler(client *kentik.Client) server.ToolHandlerFunc {
	return withContext(contextDevices, withRequestedDevices(client, func(ctx context.Context, request mcp.CallToolRequest, devices string) (*mcp.CallToolResult, error) {
		text, err := capacityReport(ctx, client, request, devices)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		return mcp.NewToolResultText(text), nil
	}))
}

// interfaceID identifies an interface by its device and SNMP IDs.
type interfaceID struct{ device, snmp string }

type interfaceInfo struct {
	DeviceID    string `json:"deviceId"`
	SNMPID      string `json:"snmpId"`
	Speed       int64  `json:"snmpSpeed"` // in Mbps, or 0 if unknown
	Description string `json:"interfaceDescription"`
	Alias       string `json:"snmpAlias"`
}

// listInterfaces fetches all interfaces. The warning is set if Kentik could
// not return some of them.
func listInterfaces(ctx context.Context, client *kentik.Client) (interfaces map[interfaceID]interfaceInfo, warning string, err error) {
	data, err := client.V6(ctx, "GET", interfacesPath, nil)
	if err != nil {
		return nil, "", err
	}
	var resp struct {
		Interfaces   []interfaceInfo `json:"interfaces"`
		InvalidCount int             `json:"invalidCount"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, "", fmt.Errorf("parse interfaces: %w", err)
	}
	interfaces = make(map[interfaceID]interfaceInfo)
	for _, i := range resp.Interfaces {
		interfaces[interfaceID{i.DeviceID, i.SNMPID}] = i
	}
	return interfaces, incompleteWarning(resp.InvalidCount, "interfaces"), nil
}

// portID matches the SNMP ID in ports like "et-0/0/1 : uplink (583)".
var portID = regexp.MustCompile(`\((\d+)\)$`)

// interfaceID returns the interface of a row of a query by InterfaceID_src
// or InterfaceID_dst. It is empty if the row has none.
func (r flowRow) interfaceID() interfaceID {
	port, ok := r["input_port"].(string)
	if !ok {
		port, _ = r["output_port"].(string)
	}
	device, ok := r["i_device_id"].(float64)
	match := portID.FindStringSubmatch(port)
	if !ok || match == nil {
		return interfaceID{}
	}
	return interfaceID{strconv.FormatFloat(device, 'f', -1, 64), match[1]}
}

// linkUsage is the traffic of an interface in bits/s.
type linkUsage struct {
	name    string
	speed   float64 // in bits/s, or 0 if unknown
	in, out float64
	percent float64 // the higher utilization of both directions
}

func capacityReport(ctx context.Context, client *kentik.Client, request mcp.CallToolRequest, devices string) (string, error) {
	lookback, err := optionalInt(request, "lookback_seconds", 3600, 60, 366*86400)
	if err != nil {
		return "", err
	}
	threshold := 0.0
	if request.GetArguments()["utilization_threshold"] != nil {
		if threshold, err = request.RequireFloat("utilization_threshold"); err != nil {
			return "", err
		}
	}
	basis, err := optionalChoice(request, "utilization_basis", "p95", "avg", "max")
	if err != nil {
		return "", err
	}
	filter, err := optionalFilter(request, "interface_description_filter")
	if err != nil {
		return "", err
	}
	filter = strings.ToLower(filter)
	aggregate := map[string]string{"p95": "p95th", "avg": "avg", "max": "max"}[basis] + "_bits_per_sec"

	links := make(map[string]*linkUsage)
	ids := make(map[string]interfaceID)
	full := false
	for _, dimension := range []string{"InterfaceID_src", "InterfaceID_dst"} {
		query, err := flowQuery(request, devices, "bytes", []string{dimension}, maxDepth)
		if err != nil {
			return "", err
		}
		query["lookback_seconds"] = lookback
		query["outsort"] = aggregate
		rows, err := topX(ctx, client, query)
		if err != nil {
			return "", fmt.Errorf("query failed: %w", err)
		}
		full = full || len(rows) >= maxDepth
		for _, r := range rows {
			id := r.interfaceID()
			if id.snmp == "0" {
				continue // flows with no interface
			}
			l := links[r.key()]
			if l == nil {
				l = &linkUsage{name: r.key()}
				links[r.key()] = l
				ids[r.key()] = id
			}
			// Flows enter a device by their source interface.
			if dimension == "InterfaceID_src" {
				l.in = r.float(aggregate)
			} else {
				l.out = r.float(aggregate)
			}
		}
	}

	interfaces, warning, err := listInterfaces(ctx, client)
	if err != nil {
		if threshold > 0 {
			return "", fmt.Errorf("cannot apply utilization_threshold, as getting interface speeds failed: %w", err)
		}
		warning = fmt.Sprintf("Warning: utilization is unknown, as getting interface speeds failed: %v", err)
	}

	var shown []*linkUsage
	unknown := 0
	for key, l := range links {
		info := interfaces[ids[key]]
		searchable := strings.ToLower(key + "\n" + info.Description + "\n" + info.Alias)
		if !strings.Contains(searchable, filter) {
			continue
		}
		l.speed = float64(info.Speed) * 1e6
		if l.speed > 0 {
			l.percent = max(l.in, l.out) / l.speed * 100
		} else {
			unknown++
			if threshold > 0 {
				continue
			}
		}
		if l.percent >= threshold {
			shown = append(shown, l)
		}
	}
	slices.SortFunc(shown, func(a, b *linkUsage) int {
		return cmp.Or(
			cmp.Compare(b.percent, a.percent),
			cmp.Compare(max(b.in, b.out), max(a.in, a.out)),
			cmp.Compare(a.name, b.name))
	})

	var sb strings.Builder
	if len(shown) == 0 {
		sb.WriteString("No interfaces match the criteria.\n")
	} else {
		fmt.Fprintf(&sb, "## Interface Capacity Report (%d interfaces, %s traffic)\n\n", len(shown), basis)
		sb.WriteString("| Interface | Speed | In | Out | Utilization |\n|---|---:|---:|---:|---:|\n")
		for _, l := range shown {
			speed, percent := "?", "?"
			if l.speed > 0 {
				speed, percent = formatBitsPerSec(l.speed), fmt.Sprintf("%.1f%%", l.percent)
			}
			fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s |\n", truncate(l.name, 110), speed,
				formatBitsPerSec(l.in), formatBitsPerSec(l.out), percent)
		}
	}
	if unknown > 0 {
		verb := "shown as ?"
		if threshold > 0 {
			verb = "left out"
		}
		fmt.Fprintf(&sb, "\nKentik does not know the speed of %d interfaces, which are %s.\n", unknown, verb)
	}
	if full {
		fmt.Fprintf(&sb, "\nWarning: only the %d interfaces with the most traffic per direction were checked. Slower ones may be missing even if they are busy. Select fewer devices to check all.\n", maxDepth)
	}
	if warning != "" {
		sb.WriteString("\n" + warning + "\n")
	}
	return sb.String(), nil
}
