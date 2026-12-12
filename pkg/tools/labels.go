package tools

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const labelsPath = "/label/v202210/labels"

func registerLabelTools(s *server.MCPServer, client *kentik.Client) {
	listLabels := mcp.NewTool("kentik_list_labels",
		mcp.WithDescription("List all device labels (tags used to group devices) in Kentik."),
	)
	s.AddTool(listLabels, makeListLabelsHandler(client))

	getLabel := mcp.NewTool("kentik_get_label",
		mcp.WithDescription("Get information about a specific device label by ID."),
		mcp.WithString("label_id",
			mcp.Required(),
			mcp.Description("The ID of the label"),
		),
	)
	s.AddTool(getLabel, makeGetLabelHandler(client))
}

func makeListLabelsHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		data, err := client.V6(ctx, "GET", labelsPath, nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list labels: %v", err)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}

func makeGetLabelHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		labelID, err := requireID(request, "label_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// V6 has no endpoint for a single label, so find it in the list.
		data, err := client.V6(ctx, "GET", labelsPath, nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get label: %v", err)), nil
		}
		var resp struct {
			Labels       []json.RawMessage `json:"labels"`
			InvalidCount int               `json:"invalidCount"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse labels: %v", err)), nil
		}
		for _, raw := range resp.Labels {
			var label struct {
				ID string `json:"id"`
			}
			if err := json.Unmarshal(raw, &label); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to parse label: %v", err)), nil
			}
			if label.ID == labelID {
				return mcp.NewToolResultText(formatJSON(raw)), nil
			}
		}
		return addWarning(mcp.NewToolResultError(fmt.Sprintf("Label %s not found", labelID)),
			incompleteWarning(resp.InvalidCount, "labels")), nil
	}
}
