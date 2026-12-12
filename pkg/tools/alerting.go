package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerAlertingTools(s *server.MCPServer, client *kentik.Client) {
	// List active alerts
	listAlertsTool := mcp.NewTool("kentik_list_alerts",
		mcp.WithDescription("List active alerts and alarms from Kentik. Shows current anomalies, threshold violations, and DDoS detections across your network."),
		mcp.WithString("status",
			mcp.Description("Filter by alert status: 'alarm' (active), 'ackReq' (needs acknowledgement), or leave empty for all, including those that cleared during the lookback."),
		),
		mcp.WithNumber("lookback_minutes",
			mcp.Description("How far back to look for alerts. Default: 60 (last hour)"),
		),
		mcp.WithNumber("limit",
			mcp.Description("Maximum number of alerts, newest first. Default: 100, maximum: 1000"),
		),
		mcp.WithBoolean("include_raw",
			mcp.Description("Include the full JSON of each alert, which can be large. Default: false"),
		),
	)
	s.AddTool(listAlertsTool, makeListAlertsHandler(client))
}

func makeListAlertsHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		lookbackMin := 60.0
		if lb, err := request.RequireFloat("lookback_minutes"); err == nil {
			lookbackMin = lb
		}

		now := time.Now().UTC()
		filters := map[string]interface{}{
			"activeAt": map[string]string{
				"start": now.Add(-time.Duration(lookbackMin * float64(time.Minute))).Format(time.RFC3339),
				"end":   now.Format(time.RFC3339),
			},
		}
		status, _ := request.RequireString("status")
		switch strings.ToLower(status) {
		case "":
		case "alarm":
			filters["states"] = []string{"ALERT_STATE_ACTIVE"}
		case "ackreq":
			filters["ackStates"] = []string{"ALERT_ACKNOWLEDGEMENT_REQUIRED"}
		default:
			return mcp.NewToolResultError(fmt.Sprintf("Unknown status '%s'. Valid: alarm, ackReq", status)), nil
		}

		limit := request.GetInt("limit", 100)
		if limit < 1 || limit > maxAlerts {
			return mcp.NewToolResultError(fmt.Sprintf("limit must be between 1 and %d", maxAlerts)), nil
		}

		alerts, more, err := listAlerts(ctx, client, filters, limit)
		if err != nil && len(alerts) == 0 {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list alerts: %v", err)), nil
		}
		if len(alerts) == 0 {
			return mcp.NewToolResultText("No alerts found."), nil
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("## Alerts (%d)\n\n", len(alerts)))
		if err != nil {
			sb.WriteString(fmt.Sprintf("Warning: some alerts are missing: %v\n\n", err))
		} else if more {
			sb.WriteString("There are more alerts than shown. Raise the limit, or narrow the status or lookback.\n\n")
		}

		parsed := make([]alert, len(alerts))
		ok := make([]bool, len(alerts))
		var sources []alertSource
		for i, raw := range alerts {
			ok[i] = json.Unmarshal(raw, &parsed[i]) == nil
			if ok[i] && !slices.Contains(sources, parsed[i].Source) {
				sources = append(sources, parsed[i].Source)
			}
		}
		policies, err := policyNames(ctx, client, sources)
		if err != nil {
			sb.WriteString(fmt.Sprintf("Policy names are unavailable: %v\n\n", err))
		}

		show := alerts // the raw JSON to append
		if !request.GetBool("include_raw", false) {
			show = nil
		}
		sb.WriteString("| Policy | State | Severity | Started | Dimension | Alert ID |\n|---|---|---|---|---|---|\n")
		for i, a := range parsed {
			if !ok[i] {
				sb.WriteString("| unrecognized alert, see raw JSON | | | | | |\n")
				if len(show) != len(alerts) {
					show = append(show, alerts[i])
				}
				continue
			}
			policy := enumLabel(a.Source.PolicyType, "POLICY_TYPE_") + " " + a.Source.ID
			if name := policies[a.Source]; name != "" {
				policy = name + " (" + policy + ")"
			}
			state := enumLabel(a.State, "ALERT_STATE_")
			if a.Acknowledgement.State == "ALERT_ACKNOWLEDGEMENT_REQUIRED" {
				state += " (ackReq)"
			}
			sb.WriteString(fmt.Sprintf("| %s | %s | %s | %s | %s | %s |\n", tableCell(policy), state,
				enumLabel(a.Severity, "SEVERITY_"), a.StartTimeAt, tableCell(a.dimension()), tableCell(a.ID)))
		}

		if len(show) > 0 {
			data, err := json.Marshal(show)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to marshal alerts: %v", err)), nil
			}
			sb.WriteString("\n<details><summary>Raw JSON</summary>\n\n```json\n")
			sb.WriteString(formatJSON(data))
			sb.WriteString("\n```\n</details>\n")
		}

		return mcp.NewToolResultText(sb.String()), nil
	}
}

const (
	maxAlerts     = 1000
	alertPageSize = 100

	// alertPageOverlap is how many alerts consecutive pages share, so that
	// alerts are not skipped if earlier ones stop matching in the meantime.
	alertPageOverlap = 10

	// maxAlertPages is enough for maxAlerts unless the API returns short pages.
	maxAlertPages = 12
)

// listAlerts fetches up to limit alerts matching filters, newest first, and
// reports whether there are more. If it fails after the first page, it returns
// the alerts so far with the error.
func listAlerts(ctx context.Context, client *kentik.Client, filters map[string]interface{}, limit int) (alerts []json.RawMessage, more bool, err error) {
	seen := make(map[string]bool)
	offset := 0
	for range maxAlertPages {
		data, err := client.V6(ctx, "POST", "/v202505/alerts", map[string]interface{}{
			"pagination": map[string]int{"limit": alertPageSize, "offset": offset},
			"sorting": map[string]interface{}{
				"fields": []map[string]string{{"by": "BY_START_TIME", "order": "ORDER_DESCENDING"}},
			},
			"filters": filters,
		})
		if err != nil {
			return alerts, true, err
		}
		var resp struct {
			Pagination struct {
				TotalCount     *int  `json:"totalCount,string"`
				HasMoreResults *bool `json:"hasMoreResults"`
			} `json:"pagination"`
			Alerts []json.RawMessage `json:"alerts"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return alerts, true, fmt.Errorf("parse alerts: %w", err)
		}

		for _, raw := range resp.Alerts {
			var a struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &a) // without an ID, keep the alert
			if a.ID != "" && seen[a.ID] {
				continue
			}
			seen[a.ID] = true
			alerts = append(alerts, raw)
		}

		n := len(resp.Alerts)
		switch p := resp.Pagination; {
		case n == 0:
			more = false
		case p.HasMoreResults != nil:
			more = *p.HasMoreResults
		case p.TotalCount != nil:
			more = offset+n < *p.TotalCount
		default:
			more = n >= alertPageSize
		}
		if len(alerts) > limit {
			return alerts[:limit], true, nil
		}
		if !more || len(alerts) == limit {
			return alerts, more, nil
		}

		offset += n
		if n > alertPageOverlap {
			offset -= alertPageOverlap
		}
	}
	return alerts, true, nil
}

// policyNames looks up the names of alert policies.
func policyNames(ctx context.Context, client *kentik.Client, sources []alertSource) (map[alertSource]string, error) {
	names := make(map[alertSource]string)
	sources = slices.DeleteFunc(sources, func(s alertSource) bool {
		return s.ID == "" || s.PolicyType == "" || s.PolicyType == "POLICY_TYPE_UNSPECIFIED" ||
			s.PolicyType == "POLICY_TYPE_INVALID_MAPPING" // deleted policy
	})
	for batch := range slices.Chunk(sources, 100) {
		data, err := client.V6(ctx, "POST", "/v202505/policies/list", map[string]interface{}{
			"pagination": map[string]int{"limit": len(batch)},
			"filters":    map[string]interface{}{"sources": batch},
		})
		if err != nil {
			return names, err
		}
		var resp struct {
			Policies []struct {
				Source alertSource `json:"source"`
				Name   string      `json:"name"`
			} `json:"policies"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return names, fmt.Errorf("parse policies: %w", err)
		}
		for _, p := range resp.Policies {
			names[p.Source] = p.Name
		}
	}
	return names, nil
}

// alertSource identifies the policy that raised an alert.
type alertSource struct {
	PolicyType string `json:"policyType"`
	ID         string `json:"id"`
}

// alert holds the fields of a V6 alert that are summarized.
type alert struct {
	ID              string      `json:"id"`
	Source          alertSource `json:"source"`
	State           string      `json:"state"`
	Severity        string      `json:"severity"`
	StartTimeAt     string      `json:"startTimeAt"`
	Acknowledgement struct {
		State string `json:"state"`
	} `json:"acknowledgement"`
	Flow struct {
		Keys map[string]alertKey `json:"alertKeyDetails"`
	} `json:"flow"`
	NMS struct {
		GroupKey map[string]string `json:"groupKey"`
	} `json:"nms"`
}

// alertKey holds the value of a dimension that a flow alert fired on.
type alertKey struct {
	Device struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"device"`
	Interface struct {
		SNMPID      string `json:"snmpId"`
		Description string `json:"description"`
		SNMPAlias   string `json:"snmpAlias"`
	} `json:"interface"`
	Site struct {
		Name string `json:"name"`
	} `json:"site"`
	ExtendedValue string `json:"extendedValue"`
}

// String describes the value. It is empty if there are no details.
func (k alertKey) String() string {
	var details []string
	for _, d := range []string{k.Device.Name, cmp.Or(k.Interface.Description, k.Interface.SNMPAlias), k.Site.Name, k.ExtendedValue} {
		if d != "" && !slices.Contains(details, d) {
			details = append(details, d)
		}
	}
	return strings.Join(details, " / ")
}

// dimension describes what the alert fired on.
func (a alert) dimension() string {
	var parts []string
	for k, v := range a.Flow.Keys {
		if value := v.String(); value != "" {
			k += "=" + value
		}
		parts = append(parts, k)
	}
	for k, v := range a.NMS.GroupKey {
		parts = append(parts, k+"="+v)
	}
	slices.Sort(parts)
	return strings.Join(parts, ", ")
}

// enumLabel turns a protobuf enum name such as SEVERITY_MAJOR into "major".
func enumLabel(name, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(name, prefix))
}

// tableCell escapes s for use in a Markdown table.
func tableCell(s string) string {
	return strings.NewReplacer("|", "\\|", "\n", " ").Replace(s)
}
