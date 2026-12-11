package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

const interfacesPath = "/interface/v202108alpha1/interfaces"

func registerInterfaceTools(s *server.MCPServer, client *kentik.Client) {
	listInterfaces := mcp.NewTool("kentik_list_interfaces",
		mcp.WithDescription("List all interfaces on a specific Kentik device."),
		mcp.WithString("device_id",
			mcp.Required(),
			mcp.Description("The ID of the device whose interfaces to list"),
		),
	)
	s.AddTool(listInterfaces, makeListInterfacesHandler(client))

	listAllInterfaces := mcp.NewTool("kentik_list_all_interfaces",
		mcp.WithDescription("List all interfaces across all active Kentik devices. Returns a JSON array with device_id, device_name, and interfaces for each device."),
	)
	s.AddTool(listAllInterfaces, makeListAllInterfacesHandler(client))

	getInterface := mcp.NewTool("kentik_get_interface",
		mcp.WithDescription("Get detailed information about a specific interface on a device."),
		mcp.WithString("device_id",
			mcp.Required(),
			mcp.Description("The ID of the device"),
		),
		mcp.WithString("interface_id",
			mcp.Required(),
			mcp.Description("The ID of the interface, as returned in the id field when listing interfaces (not its SNMP ID)"),
		),
	)
	s.AddTool(getInterface, makeGetInterfaceHandler(client))
}

func makeListInterfacesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		deviceID, err := requireID(request, "device_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6(ctx, "GET", interfacesPath+"?filters.deviceIds="+url.QueryEscape(deviceID), nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list interfaces: %v", err)), nil
		}
		var resp struct {
			Interfaces   []json.RawMessage `json:"interfaces"`
			InvalidCount int               `json:"invalidCount"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse interfaces: %v", err)), nil
		}
		if len(resp.Interfaces) == 0 {
			// The filter also matches nothing if the device does not exist.
			if _, err := client.V6(ctx, "GET", devicesPath+"/"+url.PathEscape(deviceID), nil); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to get device: %v", err)), nil
			}
		}
		return addWarning(mcp.NewToolResultText(formatJSON(data)), incompleteWarning(resp.InvalidCount, "interfaces")), nil
	}
}

type deviceInterfaceResult struct {
	DeviceID   string            `json:"device_id"`
	DeviceName string            `json:"device_name"`
	Interfaces []json.RawMessage `json:"interfaces"`
}

func makeListAllInterfacesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		devices, warning, err := listDevices(ctx, client)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list devices: %v", err)), nil
		}
		data, err := client.V6(ctx, "GET", interfacesPath, nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list interfaces: %v", err)), nil
		}
		var resp struct {
			Interfaces   []json.RawMessage `json:"interfaces"`
			InvalidCount int               `json:"invalidCount"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse interfaces: %v", err)), nil
		}

		byDevice := make(map[string][]json.RawMessage)
		for _, raw := range resp.Interfaces {
			var iface struct {
				DeviceID string `json:"deviceId"`
			}
			if err := json.Unmarshal(raw, &iface); err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to parse interface: %v", err)), nil
			}
			byDevice[iface.DeviceID] = append(byDevice[iface.DeviceID], raw)
		}

		results := []deviceInterfaceResult{}
		for _, d := range devices {
			if !d.active() {
				continue
			}
			ifaces := byDevice[d.ID]
			if ifaces == nil {
				ifaces = []json.RawMessage{}
			}
			results = append(results, deviceInterfaceResult{d.ID, d.Name, ifaces})
		}

		output, err := json.Marshal(results)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to marshal results: %v", err)), nil
		}
		res := addWarning(mcp.NewToolResultText(formatJSON(output)), warning)
		return addWarning(res, incompleteWarning(resp.InvalidCount, "interfaces")), nil
	}
}

func makeGetInterfaceHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		deviceID, err := requireID(request, "device_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		interfaceID, err := requireID(request, "interface_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6(ctx, "GET", interfacesPath+"/"+url.PathEscape(interfaceID), nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get interface: %v", err)), nil
		}
		var resp struct {
			Interface struct {
				DeviceID string `json:"deviceId"`
			} `json:"interface"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse interface: %v", err)), nil
		}
		if resp.Interface.DeviceID != deviceID {
			return mcp.NewToolResultError(fmt.Sprintf("Interface %s belongs to device %s, not %s",
				interfaceID, resp.Interface.DeviceID, deviceID)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}
