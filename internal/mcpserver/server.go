package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	demodata "gcp-finops-agent/demo-data"
	"gcp-finops-agent/internal/query"
	"gcp-finops-agent/internal/skills"
	"gcp-finops-agent/internal/tools/costdata"
	"gcp-finops-agent/internal/tools/pricing"
	"gcp-finops-agent/internal/tools/uploads"
)

const (
	mcpSessionID = "mcp-default"
	// The daily demo has its own session, so the analyzers can use it without a file_id.
	mcpDailySessionID = "mcp-daily"
)

// NewServer builds the MCP server. export is nil unless a Cloud Billing BigQuery export is configured.
func NewServer(version, billingAPIKey string, export *costdata.Export) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "gcp-finops-agent",
		Version: version,
	}, &mcp.ServerOptions{
		Instructions: "GCP FinOps Agent MCP server. Query live Google Cloud Billing Catalog list prices, analyze FOCUS/billing datasets, run sandboxed CEL FinOps calculations, and inspect Google Cloud WAF Cost Optimization playbooks. Destructive DELETE operations are blocked by design.",
	})

	pricingClient := pricing.NewClient(billingAPIKey)
	uploadStore := uploads.NewStore()
	demoDS, _ := uploadStore.Add(mcpSessionID, "gcp-focus-sample.csv", demodata.FocusSampleCSV)

	_, _ = uploadStore.Add(mcpDailySessionID, "gcp-focus-daily-sample.csv", demodata.FocusDailySampleCSV)
	costs := &costdata.Service{Uploads: uploadStore, Export: export}
	// The caller must see synthetic data for what it is, so an unset source prefers the live export.
	demoNote := " No live export is configured on this server: results describe the built-in synthetic demo data."
	if export != nil {
		demoNote = " Default source: the configured export. Use source 'upload' for the built-in synthetic demo data."
	}
	source := func(in *costdata.SourceInput) {
		if in.Source == "" && export != nil {
			in.Source = costdata.SourceBigQuery
		}
	}
	readOnly := &mcp.ToolAnnotations{ReadOnlyHint: true}
	mcp.AddTool(srv, &mcp.Tool{
		Name: "analyze_cost_breakdown", Description: costdata.BreakdownDescription + demoNote, Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in costdata.BreakdownInput) (*mcp.CallToolResult, *costdata.BreakdownOutput, error) {
		source(&in.SourceInput)
		out, err := costs.Breakdown(ctx, mcpDailySessionID, in)
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "analyze_cost_anomalies", Description: costdata.AnomalyDescription + demoNote, Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in costdata.AnomalyInput) (*mcp.CallToolResult, *costdata.AnomalyOutput, error) {
		source(&in.SourceInput)
		out, err := costs.Anomalies(ctx, mcpDailySessionID, in)
		return nil, out, err
	})
	mcp.AddTool(srv, &mcp.Tool{
		Name: "analyze_cost_allocation", Description: costdata.AllocationDescription + demoNote, Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in costdata.AllocationInput) (*mcp.CallToolResult, *costdata.AllocationOutput, error) {
		source(&in.SourceInput)
		out, err := costs.Allocation(ctx, mcpDailySessionID, in)
		return nil, out, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_pricing_catalog",
		Description: "Query live public Google Cloud Billing Catalog API list prices by service, keyword, region, usage type, and currency.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pricing.QueryInput) (*mcp.CallToolResult, *pricing.QueryResult, error) {
		res, err := pricingClient.QuerySKUs(ctx, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, res, nil
	})

	type celArgs struct {
		Expression string `json:"expression" jsonschema:"Sandboxed CEL expression supporting sum(list), avg(list), round2(num)"`
		DataJSON   string `json:"data_json,omitempty" jsonschema:"Optional JSON payload bound to variable 'data'"`
	}
	type celOut struct {
		Result any `json:"result"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "eval_cel",
		Description: "Evaluate a deterministic CEL FinOps calculation or filter over JSON data.",
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in celArgs) (*mcp.CallToolResult, celOut, error) {
		var data any
		if strings.TrimSpace(in.DataJSON) != "" {
			if err := json.Unmarshal([]byte(in.DataJSON), &data); err != nil {
				return nil, celOut{}, fmt.Errorf("invalid data_json: %w", err)
			}
		}
		res, err := query.EvalCEL(ctx, in.Expression, data)
		if err != nil {
			return nil, celOut{}, err
		}
		return nil, celOut{Result: res}, nil
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_demo_focus_billing",
		Description: "Query the built-in synthetic GCP FOCUS 1.0 billing dataset (filter, group_by, aggregations, sort) to explore FinOps insights without live GCP credentials.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in uploads.QueryInput) (*mcp.CallToolResult, *uploads.QueryOutput, error) {
		if demoDS == nil {
			return nil, nil, fmt.Errorf("demo dataset unavailable")
		}
		in.FileID = demoDS.ID
		out, err := uploadStore.Query(mcpSessionID, in)
		if err != nil {
			return nil, nil, err
		}
		return nil, out, nil
	})

	type skillArgs struct {
		Name string `json:"name,omitempty" jsonschema:"Optional skill name; leave empty to list available playbooks"`
	}
	type skillOut struct {
		Available []string `json:"available"`
		Content   string   `json:"content,omitempty"`
	}
	mcp.AddTool(srv, &mcp.Tool{
		Name:        "get_finops_playbook",
		Description: "List or read embedded Google Cloud FinOps & GKE cost optimization playbooks (WAF Cost Optimization pillar).",
	}, func(_ context.Context, _ *mcp.CallToolRequest, in skillArgs) (*mcp.CallToolResult, skillOut, error) {
		avail := skills.Names()
		name := strings.TrimSpace(in.Name)
		if name == "" {
			return nil, skillOut{Available: avail}, nil
		}
		raw, err := fs.ReadFile(skills.FS(), name+"/SKILL.md")
		if err != nil {
			return nil, skillOut{}, fmt.Errorf("unknown playbook %q (available: %s)", name, strings.Join(avail, ", "))
		}
		return nil, skillOut{Available: avail, Content: string(raw)}, nil
	})

	return srv
}

func RunStdio(ctx context.Context, srv *mcp.Server) error {
	return srv.Run(ctx, &mcp.StdioTransport{})
}

func HTTPHandler(srv *mcp.Server) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{Stateless: true}) // no session to keep, or to share between users
}
