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

		alerts, truncated, err := listAlerts(client, filters)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list alerts: %v", err)), nil
		}

		if len(alerts) == 0 {
			return mcp.NewToolResultText("No alerts found."), nil
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("## Alerts (%d)\n\n", len(alerts)))
		if truncated {
			sb.WriteString(fmt.Sprintf("Only the %d most recent alerts are shown. Narrow the status or lookback to see the rest.\n\n", len(alerts)))
		}
		sb.WriteString("| Policy | State | Severity | Started | Dimension |\n|---|---|---|---|---|\n")
		for _, raw := range alerts {
			var a alert
			if err := json.Unmarshal(raw, &a); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to parse alert: %v", err)), nil
			}
			state := enumLabel(a.State, "ALERT_STATE_")
			if a.Acknowledgement.State == "ALERT_ACKNOWLEDGEMENT_REQUIRED" {
				state += " (ackReq)"
			}
			sb.WriteString(fmt.Sprintf("| %s %s | %s | %s | %s | %s |\n",
				enumLabel(a.Source.PolicyType, "POLICY_TYPE_"), a.Source.ID, state,
				enumLabel(a.Severity, "SEVERITY_"), a.StartTimeAt, strings.ReplaceAll(a.dimension(), "|", "\\|")))
		}

		data, err := json.Marshal(alerts)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to marshal alerts: %v", err)), nil
		}
		sb.WriteString("\n<details><summary>Raw JSON</summary>\n\n```json\n")
		sb.WriteString(formatJSON(data))
		sb.WriteString("\n```\n</details>\n")

		return mcp.NewToolResultText(sb.String()), nil
	}
}

const (
	alertPageSize = 100
	maxAlerts     = 1000
)

// listAlerts fetches the alerts matching filters, newest first. It reports
// whether it stopped at maxAlerts.
func listAlerts(client *kentik.Client, filters map[string]interface{}) (alerts []json.RawMessage, truncated bool, err error) {
	for len(alerts) < maxAlerts {
		data, err := client.V6("POST", "/v202505/alerts", map[string]interface{}{
			"pagination": map[string]int{"limit": alertPageSize, "offset": len(alerts)},
			"sorting": map[string]interface{}{
				"fields": []map[string]string{{"by": "BY_START_TIME", "order": "ORDER_DESCENDING"}},
			},
			"filters": filters,
		})
		if err != nil {
			return nil, false, err
		}
		var resp struct {
			Alerts []json.RawMessage `json:"alerts"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return nil, false, fmt.Errorf("parse alerts: %w", err)
		}
		alerts = append(alerts, resp.Alerts...)
		if len(resp.Alerts) < alertPageSize {
			return alerts, false, nil
		}
	}
	return alerts, true, nil
}

// alert holds the fields of a V6 alert that are summarized.
type alert struct {
	Source struct {
		PolicyType string `json:"policyType"`
		ID         string `json:"id"`
	} `json:"source"`
	State           string `json:"state"`
	Severity        string `json:"severity"`
	StartTimeAt     string `json:"startTimeAt"`
	Acknowledgement struct {
		State string `json:"state"`
	} `json:"acknowledgement"`
	Flow struct {
		Keys map[string]struct {
			Device struct {
				Name string `json:"name"`
			} `json:"device"`
			Interface struct {
				Description string `json:"description"`
			} `json:"interface"`
			Site struct {
				Name string `json:"name"`
			} `json:"site"`
			ExtendedValue string `json:"extendedValue"`
		} `json:"alertKeyDetails"`
	} `json:"flow"`
	NMS struct {
		GroupKey map[string]string `json:"groupKey"`
	} `json:"nms"`
}

// dimension describes what the alert fired on.
func (a alert) dimension() string {
	var parts []string
	for k, v := range a.Flow.Keys {
		parts = append(parts, k+"="+cmp.Or(v.ExtendedValue, v.Interface.Description, v.Device.Name, v.Site.Name))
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
