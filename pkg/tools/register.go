package tools

import (
	"context"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// RegisterAll registers every Kentik tool and prompt on the given MCP server.
func RegisterAll(s *server.MCPServer, client *kentik.Client) {
	// Requests of the same tool call wait for rate limits together, as the
	// MCP client waits for all of them.
	s.Use(func(h server.ToolHandlerFunc) server.ToolHandlerFunc {
		return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return h(kentik.WithRetryBudget(ctx), request)
		}
	})

	registerDeviceTools(s, client)
	registerInterfaceTools(s, client)
	registerQueryTools(s, client)
	registerTopTalkersTools(s, client)
	registerPeeringTools(s, client)
	registerMultiSiteTools(s, client)
	registerCapacityPlanTools(s, client)
	registerCostTools(s, client)
	registerChangeTools(s, client)
	registerTimeSeriesTools(s, client)
	registerBGPTools(s, client)
	registerSNMPTools(s, client)
	registerAlertingTools(s, client)
	registerAlertDrilldownTools(s, client)
	registerSyntheticsTools(s, client)
	registerCloudTools(s, client)
	registerLabelTools(s, client)
	registerSiteTools(s, client)
	registerUserTools(s, client)
	registerAuditTools(s, client)
	registerTagTools(s, client)
	registerAIAdvisorTools(s, client)
	registerDimensionTools(s)
	registerContextTools(s)
	registerPrompts(s)
}
