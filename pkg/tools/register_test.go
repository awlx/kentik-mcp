package tools_test

import (
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/awlx/kentik-mcp/pkg/kentik"
	"github.com/awlx/kentik-mcp/pkg/tools"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

// connect starts a server with every tool registered and returns an
// initialized client for it. No requests reach the Kentik API.
func connect(t *testing.T) *client.Client {
	t.Helper()
	return connectWith(t, kentik.Config{Email: "user@example.com", APIToken: "test"})
}

// connectWith is like connect, with a Kentik client for cfg.
func connectWith(t *testing.T, cfg kentik.Config) *client.Client {
	t.Helper()

	s := server.NewMCPServer("test", "0.0.0", server.WithToolCapabilities(false))
	tools.RegisterAll(s, kentik.NewClient(cfg))

	c, err := client.NewInProcessClient(s)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if err := c.Start(t.Context()); err != nil {
		t.Fatalf("start client: %v", err)
	}
	var req mcp.InitializeRequest
	req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	req.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "0.0.0"}
	if _, err := c.Initialize(t.Context(), req); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	return c
}

// TestToolsMatchREADME checks that the tools a client sees are exactly those
// listed in the README.
func TestToolsMatchREADME(t *testing.T) {
	res, err := connect(t).ListTools(t.Context(), mcp.ListToolsRequest{})
	if err != nil {
		t.Fatalf("list tools: %v", err)
	}
	var got []string
	for _, tool := range res.Tools {
		got = append(got, tool.Name)
	}

	readme, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, m := range regexp.MustCompile("(?m)^\\| `(kentik_\\w+)` \\|").FindAllSubmatch(readme, -1) {
		want = append(want, string(m[1]))
	}

	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("registered tools do not match README\n got: %v\nwant: %v", got, want)
	}
}

func TestCallTool(t *testing.T) {
	var req mcp.CallToolRequest
	req.Params.Name = "kentik_list_dimensions"
	res, err := connect(t).CallTool(t.Context(), req)
	if err != nil {
		t.Fatalf("call tool: %v", err)
	}
	if res.IsError || len(res.Content) == 0 {
		t.Errorf("unexpected result: %+v", res)
	}
}
