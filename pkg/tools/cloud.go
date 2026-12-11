package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// There is no tool for Cloud Pathfinder, as its API can only create reports.
func registerCloudTools(s *server.MCPServer, client *kentik.Client) {
	s.AddTool(mcp.NewTool("kentik_list_cloud_exports",
		mcp.WithDescription("List the cloud accounts (AWS, Azure, GCP, OCI) that Kentik collects flow logs and metadata from, with the status and last error of each. This does not check whether cloud endpoints can reach each other, which only Cloud Pathfinder in the Kentik portal can do; Pathfinder needs a working AWS or Azure export."),
		mcp.WithString("provider", mcp.Description("Only list exports of this cloud provider. Default: all"), mcp.Enum("all", "aws", "azure", "gcp", "oci")),
	), makeListCloudExportsHandler(client))
}

func makeListCloudExportsHandler(client *kentik.Client) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		provider, err := optionalChoice(request, "provider", "all", "aws", "azure", "gcp", "oci")
		if err != nil {
			return mcp.NewToolResultError(err.Error()), nil
		}
		data, err := client.V6(ctx, "GET", "/cloud_export/v202506/exports", nil)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to list cloud exports: %v", err)), nil
		}
		var resp struct {
			Exports      []cloudExport `json:"exports"`
			InvalidCount int           `json:"invalidExportsCount"`
		}
		if err := json.Unmarshal(data, &resp); err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("Failed to parse cloud exports: %v", err)), nil
		}
		return addWarning(mcp.NewToolResultText(formatCloudExports(resp.Exports, provider, resp.InvalidCount)),
			incompleteWarning(resp.InvalidCount, "cloud exports")), nil
	}
}

// cloudExport has only what may be shown: exports also hold role ARNs, user
// IDs and the names of buckets and storage accounts.
type cloudExport struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Enabled  *bool  `json:"enabled"`
	Provider string `json:"cloudProvider"`
	AWS      *struct {
		RoleARN           string   `json:"iamRoleArn"`
		IsOrg             bool     `json:"awsIamRoleArnIsOrg"`
		SecondaryAccounts []string `json:"secondaryAwsAccounts"`
		Region            string   `json:"region"`
		SecondaryRegions  []string `json:"secondaryAwsRegions"`
		MetadataOnly      bool     `json:"metadataOnly"`
	} `json:"aws"`
	Azure *struct {
		Subscription string `json:"subscriptionId"`
		Location     string `json:"location"`
	} `json:"azure"`
	GCE *struct {
		Project      string `json:"project"`
		MetadataOnly bool   `json:"metadataOnly"`
	} `json:"gce"`
	OCI *struct {
		Tenancy      string `json:"ociTenancyId"`
		Region       string `json:"ociDefaultRegion"`
		MetadataOnly bool   `json:"metadataOnly"`
	} `json:"oci"`
	Status *struct {
		Status        string `json:"status"`
		Error         string `json:"errorMessage"`
		FlowFound     *bool  `json:"flowFound"`
		APIAccess     *bool  `json:"apiAccess"`
		StorageAccess *bool  `json:"storageAccountAccess"`
	} `json:"currentStatus"`
}

// provider returns the cloud provider in lower case, or "unknown".
func (e cloudExport) provider() string {
	switch p := enumLabel(e.Provider, "CLOUD_PROVIDER_"); p {
	case "gce":
		return "gcp"
	case "", "unspecified":
		return "unknown"
	default:
		return p
	}
}

// account describes what the export covers, as far as Kentik tells.
func (e cloudExport) account() string {
	switch {
	case e.AWS != nil:
		account := ""
		// E.g. arn:aws:iam::123456789012:role/name
		if arn := strings.Split(e.AWS.RoleARN, ":"); len(arn) >= 6 {
			account = arn[4]
		}
		if e.AWS.IsOrg {
			account += " (organization)"
		}
		if n := len(e.AWS.SecondaryAccounts); n > 0 {
			account += fmt.Sprintf(" + %d secondary", n)
		}
		return strings.TrimSpace(account)
	case e.Azure != nil:
		return e.Azure.Subscription
	case e.GCE != nil:
		return e.GCE.Project
	case e.OCI != nil:
		return e.OCI.Tenancy
	}
	return ""
}

func (e cloudExport) regions() string {
	switch {
	case e.AWS != nil:
		var regions []string
		for _, r := range append([]string{e.AWS.Region}, e.AWS.SecondaryRegions...) {
			if r != "" && !slices.Contains(regions, r) {
				regions = append(regions, r)
			}
		}
		return strings.Join(regions, ", ")
	case e.Azure != nil:
		return e.Azure.Location
	case e.OCI != nil:
		return e.OCI.Region
	}
	return ""
}

func (e cloudExport) metadataOnly() bool {
	return e.AWS != nil && e.AWS.MetadataOnly || e.GCE != nil && e.GCE.MetadataOnly || e.OCI != nil && e.OCI.MetadataOnly
}

// cloudHealth is in the order in which exports are listed.
type cloudHealth int

const (
	cloudFailing cloudHealth = iota
	cloudUnknown
	cloudOK
	cloudDisabled
)

func (e cloudExport) health() cloudHealth {
	switch {
	case e.Enabled != nil && !*e.Enabled:
		return cloudDisabled
	case e.Status == nil || e.Status.Status == "" && e.Status.Error == "":
		return cloudUnknown
	case e.Status.Error != "" || !strings.EqualFold(e.Status.Status, "OK"):
		return cloudFailing
	}
	return cloudOK
}

func formatCloudExports(all []cloudExport, provider string, invalidCount int) string {
	exports := slices.Clone(all)
	unknown := 0
	if provider != "all" {
		exports = slices.DeleteFunc(exports, func(e cloudExport) bool {
			if e.provider() == "unknown" {
				unknown++
			}
			return e.provider() != provider
		})
	}

	var sb strings.Builder
	sb.WriteString("## Cloud Exports\n\n")
	switch {
	case len(exports) > 0:
	case len(all) > 0:
		fmt.Fprintf(&sb, "None of the %d cloud exports that Kentik returned is known to be of provider %s.\n", len(all), provider)
	case invalidCount > 0:
		sb.WriteString("Kentik has cloud exports, but could not return any.\n")
	default:
		sb.WriteString("This Kentik account has no cloud exports, so Kentik monitors no cloud accounts. They can be set up in the Kentik portal.\n")
	}

	if len(exports) > 0 {
		slices.SortStableFunc(exports, func(a, b cloudExport) int {
			return cmp.Or(cmp.Compare(a.health(), b.health()), cmp.Compare(a.provider(), b.provider()), cmp.Compare(a.Name, b.Name))
		})
		counts := make(map[cloudHealth]int)
		for _, e := range exports {
			counts[e.health()]++
		}
		fmt.Fprintf(&sb, "%d exports: %d with status OK, %d with another status or an error, %d with unknown status, %d disabled\n\n",
			len(exports), counts[cloudOK], counts[cloudFailing], counts[cloudUnknown], counts[cloudDisabled])
		sb.WriteString("| Name | ID | Provider | Account | Region | Status | Flows found | API access | Storage access | Last error |\n|---|---|---|---|---|---|---|---|---|---|\n")
		for _, e := range exports {
			status, flows, api, storage, lastError := "unknown", "?", "?", "?", "-"
			if s := e.Status; s != nil {
				status = cmp.Or(s.Status, status)
				flows, api, storage = yesNo(s.FlowFound), yesNo(s.APIAccess), yesNo(s.StorageAccess)
				if s.Error != "" {
					lastError = truncate(redactSecrets(s.Error), 300)
				}
			}
			if e.metadataOnly() {
				flows = "metadata only"
			}
			if e.health() == cloudDisabled {
				status = "disabled, " + status
			}
			cell := func(s string) string { return tableCell(cmp.Or(s, "?")) }
			fmt.Fprintf(&sb, "| %s | %s | %s | %s | %s | %s | %s | %s | %s | %s |\n",
				cell(e.Name), cell(e.ID), cell(e.provider()), cell(e.account()), cell(e.regions()), tableCell(status), flows, api, storage, lastError)
		}
	}
	if unknown > 0 {
		fmt.Fprintf(&sb, "\n%d exports of unknown provider are left out.\n", unknown)
	}
	return sb.String()
}

func yesNo(b *bool) string {
	switch {
	case b == nil:
		return "?"
	case *b:
		return "yes"
	}
	return "no"
}

var secretPatterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	{regexp.MustCompile(`(?s)-----BEGIN .*?(-----END [^-]*-----|$)`), "[removed]"},
	// Signed URLs have credentials in the query.
	{regexp.MustCompile(`(https?://[^\s?"]+)\?[^\s"]+`), "$1?[removed]"},
	{regexp.MustCompile(`(https?://)[^\s/@"]+@`), "$1[removed]@"},
	{regexp.MustCompile(`(?i)\b(bearer|basic) [\w.~+/=-]{8,}`), "$1 [removed]"},
	{regexp.MustCompile(`\beyJ[\w.-]+`), "[removed]"},
	{regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{12,}`), "[removed]"},
	{regexp.MustCompile(`(?i)((?:password|passwd|secret|token|key|signature|sig|credentials?)\\?["']?\s*[:=]\s*\\?)("[^"]*"?|'[^']*'?|[^\s"',;&]+)`), "$1[removed]"},
}

// redactSecrets removes what may be credentials from an error message of a
// cloud provider.
func redactSecrets(s string) string {
	for _, p := range secretPatterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}
