package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"gcp-finops-agent/internal/tools/pricing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestMCPServerToolsOverInMemoryTransport(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	srv := NewServer("v0.1.0-test", pricing.NewClient(""), nil)
	client := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "1.0"}, nil)

	ct, st := mcp.NewInMemoryTransports()
	if _, err := srv.Connect(ctx, st, nil); err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer cs.Close()

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(tools.Tools) != 7 {
		t.Fatalf("expected 7 MCP tools, got %d", len(tools.Tools))
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "eval_cel",
		Arguments: map[string]any{
			"expression": "round2(12.345 * 2.0)",
		},
	})
	if err != nil {
		t.Fatalf("CallTool eval_cel: %v", err)
	}
	if res.IsError {
		t.Fatalf("eval_cel returned tool error: %+v", res)
	}

	spikes, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "analyze_cost_anomalies", Arguments: map[string]any{}})
	if err != nil || spikes.IsError {
		t.Fatalf("analyze_cost_anomalies: %v %+v", err, spikes)
	}
	text, _ := json.Marshal(spikes.StructuredContent)
	if !strings.Contains(string(text), "analytics-adhoc") {
		t.Fatalf("the demo spike is missing: %s", text)
	}
	live, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "analyze_cost_allocation", Arguments: map[string]any{"source": "bigquery"}})
	if err != nil || !live.IsError || len(live.Content) == 0 {
		t.Fatalf("an unconfigured export must be a tool error: %v %+v", err, live)
	}
	if msg, ok := live.Content[0].(*mcp.TextContent); !ok || !strings.Contains(msg.Text, "not configured") {
		t.Fatalf("unexpected error: %+v", live.Content[0])
	}
	owners, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "analyze_cost_allocation", Arguments: map[string]any{"source": "upload", "label_key": "team"}})
	if err != nil || owners.IsError {
		t.Fatalf("analyze_cost_allocation: %v %+v", err, owners)
	}
	if text, _ = json.Marshal(owners.StructuredContent); !strings.Contains(string(text), "payments") {
		t.Fatalf("owners are missing: %s", text)
	}

	pb, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name: "get_finops_playbook",
		Arguments: map[string]any{
			"name": "gke-finops",
		},
	})
	if err != nil {
		t.Fatalf("CallTool get_finops_playbook: %v", err)
	}
	if pb.IsError {
		t.Fatalf("get_finops_playbook returned error: %+v", pb)
	}
}
