# Kentik MCP Server

A [Model Context Protocol (MCP)](https://modelcontextprotocol.io/) server that provides LLM access to the [Kentik](https://www.kentik.com/) network observability platform.

> **Disclaimer:** This is an unofficial, community-maintained project and is not affiliated with, endorsed by, or supported by Kentik, Inc. "Kentik" is a trademark of Kentik, Inc. This project uses the name solely to describe its compatibility with Kentik's publicly documented APIs.

## Features

| Tool | Description |
|------|-------------|
| `kentik_list_devices` | List all registered devices |
| `kentik_search_devices` | Search/filter devices by name, site, type, or label with summarized output |
| `kentik_get_device` | Get device details by ID |
| `kentik_list_interfaces` | List interfaces on a device |
| `kentik_list_all_interfaces` | List interfaces across all devices (bulk) |
| `kentik_get_interface` | Get interface details |
| `kentik_query_data` | Query flow data with convenience filters (connect type, port, ASN, IP), device label/site shortcuts, and auto-summarization |
| `kentik_query_compare` | Compare traffic volume (bytes) vs flow rate (fps) side-by-side with skew analysis |
| `kentik_query_toptalkers` | Quick top-talkers query by IP, ASN, port, country, or interface |
| `kentik_peering_candidates` | Find networks to peer with, ranked by the traffic exchanged over transit |
| `kentik_compare_sites` | Compare the same metric across multiple sites side-by-side |
| `kentik_query_changes` | Find what changed: compare traffic with an earlier time window, e.g. a week ago |
| `kentik_query_timeseries` | Query traffic over time, to see when a spike or drop started |
| `kentik_capacity_plan` | Interface utilization relative to interface speed, with threshold filtering |
| `kentik_list_capacity_plans` | List the capacity plans configured in Kentik |
| `kentik_get_capacity_plan` | Get a capacity plan with utilization and runout dates |
| `kentik_list_cost_providers` | List the providers configured in Connectivity Costs, with search |
| `kentik_transit_cost` | What providers cost per month, the trend, and the most expensive ones per Mbps |
| `kentik_get_interface_counters` | Query per-interface bandwidth with description filtering |
| `kentik_list_bgp_monitors` | List BGP monitors |
| `kentik_get_bgp_monitor` | Get BGP monitor details |
| `kentik_get_bgp_metrics` | Check the reachability and path changes of a prefix over time |
| `kentik_get_bgp_routes` | Get origins, RPKI status, upstreams and AS paths of a prefix, and compare them with an earlier time |
| `kentik_list_alerts` | List active alerts, alarms, and anomaly detections |
| `kentik_investigate_alert` | Show the traffic behind an alert: over time, and what changed compared to an earlier time |
| `kentik_list_dimensions` | List all available query dimensions with descriptions |
| `kentik_save_context` | Save a named query context (device group + filters) for reuse |
| `kentik_list_contexts` | List saved query contexts |
| `kentik_delete_context` | Delete a saved query context |
| `kentik_query_url` | Generate a Kentik portal Data Explorer URL for a query |
| `kentik_list_synthetic_tests` | List all synthetic monitoring tests |
| `kentik_get_synthetic_test` | Get synthetic test details |
| `kentik_get_synthetic_results` | Get synthetic test probe results |
| `kentik_list_synthetic_agents` | List synthetic monitoring agents |
| `kentik_get_synthetic_agent` | Get synthetic agent details |
| `kentik_get_synthetic_trace` | Get traceroute data for a synthetic test |
| `kentik_list_cloud_exports` | List the monitored cloud accounts (AWS, Azure, GCP, OCI) and their status |
| `kentik_list_labels` | List device labels |
| `kentik_get_label` | Get label details |
| `kentik_list_sites` | List all sites |
| `kentik_get_site` | Get site details |
| `kentik_list_users` | List all users |
| `kentik_get_user` | Get user details |
| `kentik_audit_log` | Find out what was changed in Kentik, by whom and when |
| `kentik_list_tags` | List flow tags |
| `kentik_get_tag` | Get tag details |
| `kentik_ai_advisor` | Ask Kentik's AI Advisor natural language questions about your network |

## Prerequisites

- A Kentik account with API access
- Your Kentik email and API token (found in User Profile → Authentication)

## Installation

### Install with Homebrew

On macOS and Linux:

```bash
brew install fjaeckel/tap/kentik-mcp
```

`brew upgrade kentik-mcp` updates it to the latest release.

### Download a binary

Grab the archive for your platform from the [latest release](https://github.com/awlx/kentik-mcp/releases/latest), extract it, and put `kentik-mcp` somewhere on your `PATH`:

| OS | Architecture | Archive |
|----|--------------|---------|
| Linux | x86-64 | `kentik-mcp_linux_amd64.tar.gz` |
| Linux | ARM64 | `kentik-mcp_linux_arm64.tar.gz` |
| Linux | ARMv7 | `kentik-mcp_linux_armv7.tar.gz` |
| macOS | Apple Silicon | `kentik-mcp_darwin_arm64.tar.gz` |
| macOS | Intel | `kentik-mcp_darwin_amd64.tar.gz` |
| Windows | x86-64 | `kentik-mcp_windows_amd64.zip` |
| Windows | ARM64 | `kentik-mcp_windows_arm64.zip` |
| FreeBSD | x86-64 | `kentik-mcp_freebsd_amd64.tar.gz` |
| FreeBSD | ARM64 | `kentik-mcp_freebsd_arm64.tar.gz` |

`checksums.txt` in the same release holds the SHA-256 checksums.

The macOS binaries are not notarized. If you downloaded one with a browser and macOS blocks it, run `xattr -d com.apple.quarantine kentik-mcp`.

### Install with Go

Requires Go 1.27.5+.

```bash
go install github.com/awlx/kentik-mcp@latest
```

Or build from source:

```bash
git clone https://github.com/awlx/kentik-mcp.git
cd kentik-mcp
go build -o kentik-mcp .
```

## Configuration

Set the following environment variables:

| Variable | Required | Description |
|----------|----------|-------------|
| `KENTIK_EMAIL` | Yes | Your Kentik account email |
| `KENTIK_API_TOKEN` | Yes | Your Kentik API token |
| `KENTIK_REGION` | No | `US` (default) or `EU` |

```bash
export KENTIK_EMAIL=user@example.com
export KENTIK_API_TOKEN=your_api_token_here
export KENTIK_REGION=US
```

## Usage

### With VS Code / GitHub Copilot

Add to your `.vscode/mcp.json`:

```json
{
  "servers": {
    "kentik": {
      "command": "kentik-mcp",
      "env": {
        "KENTIK_EMAIL": "user@example.com",
        "KENTIK_API_TOKEN": "your_api_token_here",
        "KENTIK_REGION": "US"
      }
    }
  }
}
```

### With Claude Desktop

Add to your `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "kentik": {
      "command": "kentik-mcp",
      "env": {
        "KENTIK_EMAIL": "user@example.com",
        "KENTIK_API_TOKEN": "your_api_token_here",
        "KENTIK_REGION": "US"
      }
    }
  }
}
```

### Standalone (stdio)

```bash
./kentik-mcp
```

The server communicates over stdio using the MCP protocol.

## Example Queries

Once connected, you can ask your LLM things like:

- "Search for border routers in the NYC site"
- "Show me the top 10 destination ASNs by traffic on PNI links in the last 24 hours"
- "What's the traffic breakdown by port on external links?"
- "Query flows per second by destination port, filtered to transit links"
- "Which links are more than 80% utilized?"
- "Why is our transit traffic higher than last week?"
- "When did the traffic spike to AS15169 start?"
- "Did the BGP origin or paths of 192.0.2.0/24 change since yesterday?"
- "What synthetic tests are configured?"
- "Ask Kentik AI: How are my devices doing?"
- "Which sites have the most devices?"

## Prompts

The server offers ready-made workflows as MCP prompts. Clients show them in different ways, e.g. as slash commands. All arguments are optional, except for those in bold.

| Prompt | Arguments | Description |
|--------|-----------|-------------|
| `investigate_traffic_change` | `time`, `site`, `src_as`, `dst_as`, `prefix` | Find out when a traffic spike or drop started, and why |
| `capacity_review` | `threshold`, `days`, `site` | Find the links that approach capacity, and how fast they grow |
| `check_bgp_prefix` | **`prefix`**, `since`, `origin_as` | Check the reachability, origin and paths of a prefix |
| `peering_review` | `days`, `site` | Find out who transit traffic is exchanged with, and who to peer with |
| `daily_health_report` | `site`, `threshold` | Report on alerts, capacity, traffic and synthetic tests |

They only read data. Times are in UTC, e.g. `2025-01-31T15:00:00Z`.

## Saved Contexts

To reuse a set of devices and filters, save it with `kentik_save_context`, and pass its name as `context_name` to the query tools:

- "Save a context called 'transit' for the border devices and transit links"
- "Show the top destination ASNs in the transit context"

Other arguments override those of the context. Selecting devices in any way replaces its devices. `kentik_capacity_plan` and `kentik_get_interface_counters` only apply its devices, and `kentik_compare_sites` only its filters.

## API Coverage

This MCP server covers:

- **V6 APIs**: Devices, interfaces, users, sites, labels, flow tags, alerts, capacity plans, BGP monitoring, synthetic monitoring (tests, agents, results, traces), and AI Advisor
- **V5 Query API**: Flow data queries and Data Explorer URLs, for which Kentik offers no V6 equivalent

Kentik designates the V6 Interface and Flow Tag APIs as alpha and the Device API as beta, so they may change.

For full Kentik API documentation, see: https://kb.kentik.com/docs/apis-overview

## Rate Limits

Kentik applies rate limits per customer. Key limits:

| Limit | Non-query APIs | Query API |
|-------|---------------|-----------|
| Max concurrent | 1 | 4 |
| Soft limit/min | 20 | 30 |
| Hard limit/min | 60 | 100 |
| Hourly limit | 3,750 | 1,500 |

AI Advisor has additional limits: 4 requests/min for create/update, 60 requests/min for polling.

If Kentik rejects a request because of a rate limit, the server waits and retries it. It waits for up to 30 seconds per tool call, and fails right away if Kentik asks to wait for longer.

## Releasing

Every merge to `main` that changes the Go code or its dependencies publishes a release, with release notes generated from the commits. The commit subjects since the last release choose the version:

| Commits since the last release | Version |
|--------------------------------|---------|
| `feat!: ...` (any type with `!`) or a `BREAKING CHANGE:` footer | major |
| `feat: ...` or `Add ...` | minor |
| Anything else | patch |

To choose the version yourself, label the pull request `release:patch`, `release:minor` or `release:major` before merging it. The label replaces the rules above for that pull request's commits, and forces a release even if no Go code changed. If several pull requests are released together, the biggest change wins.

Don't push version tags by hand: the workflow creates them, and it treats any tag it finds as already released.

A new major version also needs the module path in `go.mod` to end in `/v2`, `/v3` and so on. The release fails until it does.

## License

MIT — see [LICENSE](LICENSE).

This project is not affiliated with Kentik, Inc.
