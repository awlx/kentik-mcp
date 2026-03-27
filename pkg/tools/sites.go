package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func registerSiteTools(s *server.MCPServer, client *kentik.Client) {
	listSites := mcp.NewTool("kentik_list_sites",
		mcp.WithDescription("List all sites in Kentik. Sites are groups of devices based on geographic location."),
	)
	s.AddTool(listSites, makeListSitesHandler(client))

	getSite := mcp.NewTool("kentik_get_site",
		mcp.WithDescription("Get detailed information about a specific site by ID."),
		mcp.WithString("site_id",
			mcp.Required(),
			mcp.Description("The ID of the site"),
		),
	)
	s.AddTool(getSite, makeGetSiteHandler(client))

	upsertSite := mcp.NewTool("kentik_upsert_site",
		mcp.WithDescription("Create or update a site in Kentik. If a site with the given name already exists it will be updated; otherwise a new site is created. Designed for bulk provisioning from a CSV file: the AI agent reads each row and calls this tool once per site."),
		mcp.WithString("name",
			mcp.Required(),
			mcp.Description("Name of the site. Used as the unique match key: if a site with this name already exists it will be updated."),
		),
		mcp.WithNumber("lat",
			mcp.Description("Latitude of the site location in signed decimal degrees. E.g. 37.7749."),
		),
		mcp.WithNumber("lon",
			mcp.Description("Longitude of the site location in signed decimal degrees. E.g. -122.4194."),
		),
		mcp.WithString("site_type",
			mcp.Description("Classification of the site. Valid values: SITE_TYPE_DATA_CENTER, SITE_TYPE_CLOUD, SITE_TYPE_BRANCH, SITE_TYPE_CONNECTIVITY, SITE_TYPE_CUSTOMER, SITE_TYPE_OTHER. Defaults to SITE_TYPE_OTHER if not provided."),
		),
		mcp.WithString("address",
			mcp.Description("Street address of the site."),
		),
		mcp.WithString("city",
			mcp.Description("City where the site is located (full name)."),
		),
		mcp.WithString("region",
			mcp.Description("Geographic region (e.g. state or province) where the site is located."),
		),
		mcp.WithString("postal_code",
			mcp.Description("Postal or ZIP code of the site."),
		),
		mcp.WithString("country",
			mcp.Description("Country where the site is located. Must be a 2-letter ISO 3166-1 alpha-2 country code (e.g. 'US', 'DE', 'GB')."),
		),
		mcp.WithString("site_market",
			mcp.Description("Name of the Site Market this site belongs to."),
		),
		mcp.WithString("infrastructure_networks",
			mcp.Description("Comma-separated list of IP address prefixes in CIDR notation used in infrastructure networks at this site. E.g. '10.0.0.0/8,192.168.1.0/24'."),
		),
		mcp.WithString("user_access_networks",
			mcp.Description("Comma-separated list of IP address prefixes in CIDR notation used in user access networks at this site. E.g. '172.16.0.0/12'."),
		),
		mcp.WithString("other_networks",
			mcp.Description("Comma-separated list of IP address prefixes in CIDR notation used in other networks at this site."),
		),
	)
	s.AddTool(upsertSite, makeUpsertSiteHandler(client))
}

func makeListSitesHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		data, err := client.V6("GET", "/site/v202211/sites", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list sites: %v", err)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}

func makeGetSiteHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		siteID, err := request.RequireString("site_id")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6("GET", fmt.Sprintf("/site/v202211/sites/%s", siteID), nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to get site: %v", err)), nil
		}
		return mcp.NewToolResultText(formatJSON(data)), nil
	}
}

// splitCIDRs splits a comma-separated string of CIDR prefixes into a trimmed
// slice, discarding any empty entries.
func splitCIDRs(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func makeUpsertSiteHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		name, err := request.RequireString("name")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}

		// Build the site payload from the provided parameters.
		// The V6 API uses "title" for the user-visible site name.
		site := map[string]interface{}{
			"title": name,
		}

		if lat, err := request.RequireFloat("lat"); err == nil {
			site["lat"] = lat
		}
		if lon, err := request.RequireFloat("lon"); err == nil {
			site["lon"] = lon
		}
		siteType := "SITE_TYPE_OTHER"
		if v, err := request.RequireString("site_type"); err == nil && v != "" {
			siteType = v
		}
		site["type"] = siteType
		if siteMarket, err := request.RequireString("site_market"); err == nil && siteMarket != "" {
			site["siteMarket"] = siteMarket
		}

		// Build postalAddress only when at least one field is supplied.
		postalAddr := map[string]interface{}{}
		if v, err := request.RequireString("address"); err == nil && v != "" {
			postalAddr["address"] = v
		}
		if v, err := request.RequireString("city"); err == nil && v != "" {
			postalAddr["city"] = v
		}
		if v, err := request.RequireString("region"); err == nil && v != "" {
			postalAddr["region"] = v
		}
		if v, err := request.RequireString("postal_code"); err == nil && v != "" {
			postalAddr["postalCode"] = v
		}
		if v, err := request.RequireString("country"); err == nil && v != "" {
			postalAddr["country"] = v
		}
		if len(postalAddr) > 0 {
			site["postalAddress"] = postalAddr
		}

		// Build ipAddressClassification when at least one network list is supplied.
		ipClass := map[string]interface{}{}
		if v, err := request.RequireString("infrastructure_networks"); err == nil && v != "" {
			ipClass["infrastructureNetworks"] = splitCIDRs(v)
		}
		if v, err := request.RequireString("user_access_networks"); err == nil && v != "" {
			ipClass["userAccessNetworks"] = splitCIDRs(v)
		}
		if v, err := request.RequireString("other_networks"); err == nil && v != "" {
			ipClass["otherNetworks"] = splitCIDRs(v)
		}
		if len(ipClass) > 0 {
			site["addressClassification"] = ipClass
		}

		// List existing sites via the V6 API to detect a name match.
		listData, err := client.V6("GET", "/site/v202211/sites", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list sites: %v", err)), nil
		}

		var listResp struct {
			Sites []struct {
				ID    string `json:"id"`
				Title string `json:"title"`
			} `json:"sites"`
		}
		if err := json.Unmarshal(listData, &listResp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse sites response: %v", err)), nil
		}

		var existingID string
		for _, s := range listResp.Sites {
			if s.Title == name {
				existingID = s.ID
				break
			}
		}

		body := map[string]interface{}{"site": site}

		if existingID != "" {
			// Site exists — update it.
			site["id"] = existingID
			data, err := client.V6("PUT", fmt.Sprintf("/site/v202211/sites/%s", existingID), body)
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("Failed to update site: %v", err)), nil
			}
			return mcp.NewToolResultText(fmt.Sprintf("Updated existing site (id=%s):\n%s", existingID, formatJSON(data))), nil
		}

		// Site does not exist — create it.
		data, err := client.V6("POST", "/site/v202211/sites", body)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to create site: %v", err)), nil
		}
		return mcp.NewToolResultText(fmt.Sprintf("Created new site:\n%s", formatJSON(data))), nil
	}
}
