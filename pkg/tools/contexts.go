package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// QueryContext is a saved set of query parameters that can be reused.
type QueryContext struct {
	Name           string   `json:"name"`
	Description    string   `json:"description,omitempty"`
	DeviceNames    string   `json:"device_names,omitempty"`
	SiteName       string   `json:"site_name,omitempty"`
	DeviceLabel    string   `json:"device_label,omitempty"`
	DstConnectType string   `json:"dst_connect_type,omitempty"`
	SrcConnectType string   `json:"src_connect_type,omitempty"`
	Port           string   `json:"port,omitempty"`
	DstAS          string   `json:"dst_as,omitempty"`
	SrcAS          string   `json:"src_as,omitempty"`
	SrcIP          string   `json:"src_ip,omitempty"`
	DstIP          string   `json:"dst_ip,omitempty"`
	Protocol       string   `json:"protocol,omitempty"`
	FiltersJSON    string   `json:"filters_json,omitempty"`
	Tags           []string `json:"tags,omitempty"`
}

type QueryContextFile struct {
	Contexts []QueryContext `json:"contexts"`
}

func registerContextTools(s *server.MCPServer) {
	saveContext := mcp.NewTool("kentik_save_context",
		mcp.WithDescription("Save a named query context (device group + filters) for reuse. Contexts are stored in ~/.kentik-mcp-contexts.json. Pass context_name to the query tools to apply it."),
		mcp.WithString("name",
			mcp.Required(),
			mcp.Description("Unique name for this context. E.g. 'borders', 'external-traffic', 'core-routers'."),
		),
		mcp.WithString("description",
			mcp.Description("Human-readable description of what this context covers."),
		),
		mcp.WithString("device_names",
			mcp.Description("Comma-delimited device names to save. Only one of device_names, site_name and device_label can be saved."),
		),
		mcp.WithString("site_name",
			mcp.Description("Site name to save."),
		),
		mcp.WithString("device_label",
			mcp.Description("Device label to save."),
		),
		mcp.WithString("dst_connect_type",
			mcp.Description("Destination connectivity type filter to save."),
		),
		mcp.WithString("src_connect_type",
			mcp.Description("Source connectivity type filter to save."),
		),
		mcp.WithString("port",
			mcp.Description("Port filter to save."),
		),
		mcp.WithString("dst_as",
			mcp.Description("Destination AS filter to save."),
		),
		mcp.WithString("src_as",
			mcp.Description("Source AS filter to save."),
		),
		mcp.WithString("src_ip",
			mcp.Description("Source IP or CIDR filter to save."),
		),
		mcp.WithString("dst_ip",
			mcp.Description("Destination IP or CIDR filter to save."),
		),
		mcp.WithString("protocol",
			mcp.Description("IP protocol number filter to save, e.g. 6 for TCP."),
		),
		mcp.WithString("filters_json",
			mcp.Description("Raw JSON of complex filters to save, as for kentik_query_data."),
		),
	)
	s.AddTool(saveContext, makeSaveContextHandler())

	listContexts := mcp.NewTool("kentik_list_contexts",
		mcp.WithDescription("List all saved query contexts. Shows the name, description, and parameters of each saved context."),
	)
	s.AddTool(listContexts, makeListContextsHandler())

	deleteContext := mcp.NewTool("kentik_delete_context",
		mcp.WithDescription("Delete a saved query context by name."),
		mcp.WithString("name",
			mcp.Required(),
			mcp.Description("Name of the context to delete."),
		),
	)
	s.AddTool(deleteContext, makeDeleteContextHandler())
}

func contextFilePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".kentik-mcp-contexts.json")
}

func loadContexts() (*QueryContextFile, error) {
	data, err := os.ReadFile(contextFilePath())
	if err != nil {
		if os.IsNotExist(err) {
			return &QueryContextFile{}, nil
		}
		return nil, err
	}
	var cf QueryContextFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return nil, err
	}
	for i := range cf.Contexts {
		cf.Contexts[i].Name = strings.TrimSpace(cf.Contexts[i].Name)
	}
	return &cf, nil
}

func saveContexts(cf *QueryContextFile) error {
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(contextFilePath(), data, 0644)
}

// checkDevices fails if the context selects devices in several ways, as queries
// only support one at a time.
func (qc QueryContext) checkDevices() error {
	var selectors []string
	for _, s := range []struct{ name, value string }{
		{"device_names", qc.DeviceNames}, {"site_name", qc.SiteName}, {"device_label", qc.DeviceLabel},
	} {
		if s.value != "" {
			selectors = append(selectors, s.name)
		}
	}
	if len(selectors) > 1 {
		return fmt.Errorf("context '%s' selects devices by %s, but a context can only use one of them", qc.Name, strings.Join(selectors, " and "))
	}
	return nil
}

// getContext returns a saved context by name.
func getContext(name string) (QueryContext, error) {
	cf, err := loadContexts()
	if err != nil {
		return QueryContext{}, fmt.Errorf("failed to load contexts: %w", err)
	}
	var names []string
	for _, c := range cf.Contexts {
		if strings.EqualFold(c.Name, name) {
			return c, nil
		}
		names = append(names, c.Name)
	}
	if len(names) == 0 {
		return QueryContext{}, fmt.Errorf("context '%s' not found, as none are saved", name)
	}
	return QueryContext{}, fmt.Errorf("context '%s' not found. Saved contexts: %s", name, strings.Join(names, ", "))
}

// contextParts are the parts of a context that apply to a tool.
type contextParts int

const (
	contextDevices contextParts = 1 << iota
	contextFilters
)

// withContextName adds the argument for withContext.
func withContextName() mcp.ToolOption {
	return mcp.WithString("context_name",
		mcp.Description("Apply the devices and filters of a context saved with kentik_save_context. Other arguments override it."),
	)
}

// withContext adds the parameters of the saved context that a request names,
// if any, to its arguments.
func withContext(parts contextParts, h server.ToolHandlerFunc) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name, err := optionalString(request, "context_name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if name == "" {
			return h(ctx, request)
		}
		qc, err := getContext(name)
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		args := maps.Clone(request.GetArguments())
		given := func(key string) bool {
			if s, ok := args[key].(string); ok {
				return strings.TrimSpace(s) != ""
			}
			return args[key] != nil
		}
		devices := map[string]string{
			"device_name":  qc.DeviceNames,
			"site_name":    qc.SiteName,
			"device_label": qc.DeviceLabel,
		}
		// Each of them selects devices, so any overrides them all.
		overridden := given("device_name") || given("site_name") || given("device_label")
		if parts&contextDevices != 0 && !overridden {
			if err := qc.checkDevices(); err != nil { // saved by an older version
				return mcp.NewToolResultError(err.Error() + ". Save it again."), nil
			}
		}
		filters := map[string]string{
			"dst_connect_type": qc.DstConnectType,
			"src_connect_type": qc.SrcConnectType,
			"port":             qc.Port,
			"dst_as":           qc.DstAS,
			"src_as":           qc.SrcAS,
			"src_ip":           qc.SrcIP,
			"dst_ip":           qc.DstIP,
			"protocol":         qc.Protocol,
			"filters_json":     qc.FiltersJSON,
		}
		var warnings []string
		for _, p := range []struct {
			part    contextParts
			name    string
			params  map[string]string
			ignored bool
		}{
			{contextDevices, "devices", devices, overridden},
			{contextFilters, "filters", filters, false},
		} {
			for key, value := range p.params {
				if value == "" {
					delete(p.params, key)
				}
			}
			if len(p.params) == 0 || p.ignored {
				continue
			}
			if parts&p.part == 0 {
				warnings = append(warnings, fmt.Sprintf("Note: the %s of context '%s' were not applied, as this tool does not support them.", p.name, qc.Name))
				continue
			}
			for key, value := range p.params {
				if !given(key) {
					args[key] = value
				}
			}
		}
		request.Params.Arguments = args
		res, err := h(ctx, request)
		if err != nil {
			return nil, err
		}
		return addWarning(res, strings.Join(warnings, "\n")), nil
	}
}

func makeSaveContextHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name, err := request.RequireString("name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		name = strings.TrimSpace(name)
		if name == "" {
			return mcp.NewToolResultError("name is empty"), nil
		}

		qc := QueryContext{Name: name}
		for key, field := range map[string]*string{
			"description":  &qc.Description,
			"device_names": &qc.DeviceNames,
			"site_name":    &qc.SiteName,
			"device_label": &qc.DeviceLabel,
			"filters_json": &qc.FiltersJSON,
		} {
			if *field, err = optionalString(request, key); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}
		if err := qc.checkDevices(); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		if _, err := buildFilters(request); err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		// Each filter that buildFilters accepts must be saved, or a query
		// with the context would silently be broader than intended.
		for key, field := range map[string]*string{
			"src_connect_type": &qc.SrcConnectType,
			"dst_connect_type": &qc.DstConnectType,
			"src_ip":           &qc.SrcIP,
			"dst_ip":           &qc.DstIP,
			"port":             &qc.Port,
			"protocol":         &qc.Protocol,
			"src_as":           &qc.SrcAS,
			"dst_as":           &qc.DstAS,
		} {
			if *field, err = optionalFilter(request, key); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
		}

		cf, err := loadContexts()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to load contexts: %v", err)), nil
		}

		// Replace existing or append
		found := false
		for i, c := range cf.Contexts {
			if strings.ToLower(c.Name) == strings.ToLower(name) {
				cf.Contexts[i] = qc
				found = true
				break
			}
		}
		if !found {
			cf.Contexts = append(cf.Contexts, qc)
		}

		if err := saveContexts(cf); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to save: %v", err)), nil
		}

		return mcp.NewToolResultText(fmt.Sprintf("Context '%s' saved (%s).", name, contextFilePath())), nil
	}
}

func makeListContextsHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		cf, err := loadContexts()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to load contexts: %v", err)), nil
		}

		if len(cf.Contexts) == 0 {
			return mcp.NewToolResultText("No saved contexts. Use kentik_save_context to create one."), nil
		}

		var sb strings.Builder
		sb.WriteString(fmt.Sprintf("## Saved Query Contexts (%d)\n\n", len(cf.Contexts)))
		for _, c := range cf.Contexts {
			sb.WriteString(fmt.Sprintf("### %s\n", c.Name))
			if c.Description != "" {
				sb.WriteString(fmt.Sprintf("*%s*\n", c.Description))
			}
			if c.DeviceNames != "" {
				sb.WriteString(fmt.Sprintf("- device_names: `%s`\n", c.DeviceNames))
			}
			if c.SiteName != "" {
				sb.WriteString(fmt.Sprintf("- site_name: `%s`\n", c.SiteName))
			}
			if c.DeviceLabel != "" {
				sb.WriteString(fmt.Sprintf("- device_label: `%s`\n", c.DeviceLabel))
			}
			if c.DstConnectType != "" {
				sb.WriteString(fmt.Sprintf("- dst_connect_type: `%s`\n", c.DstConnectType))
			}
			if c.SrcConnectType != "" {
				sb.WriteString(fmt.Sprintf("- src_connect_type: `%s`\n", c.SrcConnectType))
			}
			if c.Port != "" {
				sb.WriteString(fmt.Sprintf("- port: `%s`\n", c.Port))
			}
			if c.DstAS != "" {
				sb.WriteString(fmt.Sprintf("- dst_as: `%s`\n", c.DstAS))
			}
			if c.SrcAS != "" {
				sb.WriteString(fmt.Sprintf("- src_as: `%s`\n", c.SrcAS))
			}
			for _, f := range []struct{ key, value string }{
				{"src_ip", c.SrcIP}, {"dst_ip", c.DstIP}, {"protocol", c.Protocol},
			} {
				if f.value != "" {
					sb.WriteString(fmt.Sprintf("- %s: `%s`\n", f.key, f.value))
				}
			}
			if c.FiltersJSON != "" {
				sb.WriteString(fmt.Sprintf("- filters_json: `%s`\n", c.FiltersJSON))
			}
			sb.WriteString("\n")
		}
		return mcp.NewToolResultText(sb.String()), nil
	}
}

func makeDeleteContextHandler() server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name, err := request.RequireString("name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		cf, err := loadContexts()
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to load contexts: %v", err)), nil
		}

		nameLower := strings.ToLower(strings.TrimSpace(name))
		var newContexts []QueryContext
		found := false
		for _, c := range cf.Contexts {
			if strings.ToLower(c.Name) == nameLower {
				found = true
				continue
			}
			newContexts = append(newContexts, c)
		}
		if !found {
			return mcp.NewToolResultError(fmt.Sprintf("Context '%s' not found.", name)), nil
		}
		cf.Contexts = newContexts

		if err := saveContexts(cf); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to save: %v", err)), nil
		}

		return mcp.NewToolResultText(fmt.Sprintf("Context '%s' deleted.", name)), nil
	}
}
