package mcpserver

import (
	"bufio"
	"context"
	"fmt"
	"io"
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
func NewServer(version string, prices *pricing.Client, export *costdata.Export) *mcp.Server {
	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "gcp-finops-agent",
		Version: version,
	}, &mcp.ServerOptions{
		Instructions: "GCP FinOps Agent MCP server. Query live Google Cloud Billing Catalog list prices, analyze FOCUS/billing datasets, run sandboxed CEL FinOps calculations, and inspect Google Cloud WAF Cost Optimization playbooks. Destructive DELETE operations are blocked by design.",
	})

	uploadStore := uploads.NewStore()
	demoDS, _ := uploadStore.Add(mcpSessionID, demodata.FocusSampleName, demodata.FocusSampleCSV)

	_, _ = uploadStore.Add(mcpDailySessionID, demodata.FocusDailySampleName, demodata.FocusDailySampleCSV)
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
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in pricing.QueryInput) (*mcp.CallToolResult, *pricing.QueryResult, error) {
		res, err := prices.QuerySKUs(ctx, in)
		return nil, res, err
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
		Annotations: readOnly,
	}, func(ctx context.Context, _ *mcp.CallToolRequest, in celArgs) (*mcp.CallToolResult, celOut, error) {
		res, err := query.EvalJSON(ctx, in.Expression, in.DataJSON)
		return nil, celOut{Result: res}, err
	})

	mcp.AddTool(srv, &mcp.Tool{
		Name:        "query_demo_focus_billing",
		Description: "Query the built-in synthetic GCP FOCUS 1.0 billing dataset (filter, group_by, aggregations, sort) to explore FinOps insights without live GCP credentials.",
		Annotations: readOnly,
	}, func(_ context.Context, _ *mcp.CallToolRequest, in uploads.QueryInput) (*mcp.CallToolResult, *uploads.QueryOutput, error) {
		if demoDS == nil {
			return nil, nil, fmt.Errorf("demo dataset unavailable")
		}
		in.FileID = demoDS.ID
		out, err := uploadStore.Query(mcpSessionID, in)
		return nil, out, err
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
		Annotations: readOnly,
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

// HTTPHandler takes one call per request. The protocol dropped batches, and one batch could start
// thousands of billed queries while it counts as a single request.
func HTTPHandler(srv *mcp.Server) http.Handler {
	h := mcp.NewStreamableHTTPHandler(func(_ *http.Request) *mcp.Server {
		return srv
	}, &mcp.StreamableHTTPOptions{Stateless: true}) // no session to keep, or to share between users
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := bufio.NewReader(r.Body)
		for {
			c, err := body.ReadByte()
			if err != nil || !strings.ContainsRune(" \t\r\n", rune(c)) {
				if c == '[' {
					http.Error(w, "send one call per request: batches are not supported", http.StatusBadRequest)
					return
				}
				_ = body.UnreadByte()
				break
			}
		}
		r.Body = struct {
			io.Reader
			io.Closer
		}{body, r.Body}
		h.ServeHTTP(w, r)
	})
}
