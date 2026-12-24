package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	demodata "gcp-finops-agent/demo-data"
	"gcp-finops-agent/internal/agent"
	"gcp-finops-agent/internal/mcpserver"
	"gcp-finops-agent/internal/netguard"
	"gcp-finops-agent/internal/tools/artifacts"
	"gcp-finops-agent/internal/tools/costdata"
	"gcp-finops-agent/internal/tools/uploads"
	"gcp-finops-agent/internal/web"
)

var version = "v0.1.0-dev"

const openHelp = "Listen on the network without a login; not possible with live billing data"

func main() {
	root := &cobra.Command{
		Use:   "gcp-finops",
		Short: "Go-first AI FinOps & InfraOps agent for Google Cloud Platform",
		// Configuration and API errors are not usage errors.
		SilenceUsage: true,
	}

	root.AddCommand(
		newServeCmd(),
		newMCPCmd(),
		newAskCmd(),
		newAnalyzeCmd(),
		&cobra.Command{
			Use:   "version",
			Short: "Print version",
			Run: func(_ *cobra.Command, _ []string) {
				fmt.Println(version)
			},
		},
	)

	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

// liveExport builds the BigQuery source, or returns nil when it is not configured.
func liveExport(cfg agent.Config) (*costdata.Export, error) {
	return costdata.NewExport(cfg.BillingTable, cfg.BQJobProject, cfg.BQLocation, cfg.BQMaxBytesBilled)
}

// protect adds the access checks. The HTTP endpoints have no login of their own, so they are served
// only to this machine or behind Identity-Aware Proxy: anyone else who can reach the server could use
// its model budget and Google credentials. The open flag allows it for a server without billing data.
func protect(addr, iapAudience string, open bool, export *costdata.Export, h http.Handler) (http.Handler, error) {
	if iapAudience != "" {
		if err := netguard.CheckIAPAudience(iapAudience); err != nil {
			return nil, err
		}
		h = netguard.RequireIAP(iapAudience, h)
	} else if !netguard.IsLoopback(addr) && (export != nil || !open) {
		return nil, fmt.Errorf("refusing to listen on %s without a login: use 127.0.0.1, or put Identity-Aware Proxy in front and set FINOPS_IAP_AUDIENCE", addr)
	}
	return netguard.Protect(addr, h), nil
}

func newServeCmd() *cobra.Command {
	var addr string
	var open bool
	var provider string
	var model string

	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the single-binary Web UI, SSE API, and Streamable HTTP MCP server (/mcp)",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			cfg := agent.ConfigFromEnv()
			if provider != "" {
				cfg.Provider = agent.Provider(provider)
				if model == "" {
					cfg.Model = agent.DefaultModel(cfg.Provider)
				}
			}
			if model != "" {
				cfg.Model = model
			}

			export, err := liveExport(cfg)
			if err != nil {
				return err
			}
			uploadStore := uploads.NewStore()
			artifactStore := artifacts.NewStore()
			rt, initErr := agent.NewRuntime(ctx, cfg, uploadStore, artifactStore, export)

			webSrv, err := web.NewServer(version, cfg, rt, initErr, uploadStore, artifactStore, export)
			if err != nil {
				return err
			}

			handler, err := protect(addr, cfg.IAPAudience, open, export, webSrv)
			if err != nil {
				return err
			}
			httpSrv := &http.Server{
				Addr:              addr,
				Handler:           handler,
				ReadHeaderTimeout: 10 * time.Second,
			}

			go func() {
				<-ctx.Done()
				shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				_ = httpSrv.Shutdown(shutCtx)
			}()

			fmt.Fprintf(os.Stderr, "GCP FinOps Agent %s listening on http://%s (provider=%s, model=%s, mcp=/mcp)\n",
				version, addr, cfg.Provider, cfg.Model)
			if export != nil {
				fmt.Fprintf(os.Stderr, "Live billing source: %s (queries run in and are billed to %s)\n", export.Table, export.Client.Project)
			}
			if initErr != nil {
				fmt.Fprintf(os.Stderr, "Note: %v (UI and upload/demo tools still available)\n", initErr)
			}

			if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8080", "HTTP listen address")
	cmd.Flags().BoolVar(&open, "allow-unauthenticated", false, openHelp)
	cmd.Flags().StringVar(&provider, "provider", "", "Override FINOPS_PROVIDER (gemini|openai|anthropic)")
	cmd.Flags().StringVar(&model, "model", "", "Override FINOPS_MODEL")
	return cmd
}

func newMCPCmd() *cobra.Command {
	var transport string
	var addr string
	var open bool

	cmd := &cobra.Command{
		Use:   "mcp",
		Short: "Run as an MCP server (stdio or Streamable HTTP) for IDEs and CLI coding agents",
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			cfg := agent.ConfigFromEnv()
			export, err := liveExport(cfg)
			if err != nil {
				return err
			}
			srv := mcpserver.NewServer(version, cfg.GCPBillingAPIKey, export)

			switch transport {
			case "stdio":
				return mcpserver.RunStdio(ctx, srv)
			case "http":
				mux := http.NewServeMux()
				mux.Handle("/mcp", mcpserver.HTTPHandler(srv))
				handler, err := protect(addr, cfg.IAPAudience, open, export, mux)
				if err != nil {
					return err
				}
				httpSrv := &http.Server{
					Addr:              addr,
					Handler:           handler,
					ReadHeaderTimeout: 10 * time.Second,
				}
				go func() {
					<-ctx.Done()
					shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = httpSrv.Shutdown(shutCtx)
				}()
				fmt.Fprintf(os.Stderr, "GCP FinOps MCP server listening on http://%s/mcp\n", addr)
				if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					return err
				}
				return nil
			default:
				return fmt.Errorf("unsupported transport %q (use stdio or http)", transport)
			}
		},
	}

	cmd.Flags().StringVar(&transport, "transport", "stdio", "MCP transport: stdio or http")
	cmd.Flags().StringVar(&addr, "addr", "127.0.0.1:8090", "Listen address when --transport=http")
	cmd.Flags().BoolVar(&open, "allow-unauthenticated", false, openHelp)
	return cmd
}

func newAskCmd() *cobra.Command {
	var provider string
	var model string
	var filePath string
	var useDemo bool

	cmd := &cobra.Command{
		Use:   "ask [question]",
		Short: "Run a single FinOps question headlessly from the CLI",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()

			cfg := agent.ConfigFromEnv()
			if provider != "" {
				cfg.Provider = agent.Provider(provider)
				if model == "" {
					cfg.Model = agent.DefaultModel(cfg.Provider)
				}
			}
			if model != "" {
				cfg.Model = model
			}

			uploadStore := uploads.NewStore()
			artifactStore := artifacts.NewStore()
			const cliSession = "cli-oneshot"

			if useDemo {
				if _, err := uploadStore.Add(cliSession, "gcp-focus-sample.csv", demodata.FocusSampleCSV); err != nil {
					return err
				}
				if _, err := uploadStore.Add(cliSession, "gcp-focus-daily-sample.csv", demodata.FocusDailySampleCSV); err != nil {
					return err
				}
			}
			if filePath != "" {
				raw, err := os.ReadFile(filePath)
				if err != nil {
					return fmt.Errorf("read file %s: %w", filePath, err)
				}
				if _, err := uploadStore.Add(cliSession, filePath, raw); err != nil {
					return err
				}
			}

			export, err := liveExport(cfg)
			if err != nil {
				return err
			}
			rt, err := agent.NewRuntime(ctx, cfg, uploadStore, artifactStore, export)
			if err != nil {
				return err
			}

			err = rt.RunTurn(ctx, "cli-user", cliSession, args[0], func(ev agent.TurnEvent) {
				switch ev.Type {
				case "delta":
					fmt.Print(ev.Text)
				case "tool_call":
					fmt.Fprintf(os.Stderr, "[tool] %s\n", ev.ToolName)
				case "artifact":
					if ev.Artifact != nil {
						fmt.Fprintf(os.Stderr, "[artifact] %s (%s, %d bytes)\n", ev.Artifact.Filename, ev.Artifact.Kind, ev.Artifact.SizeBytes)
					}
				case "error":
					fmt.Fprintf(os.Stderr, "\n[error] %s\n", ev.Error)
				}
			})
			fmt.Println()
			return err
		},
	}

	cmd.Flags().StringVar(&provider, "provider", "", "Override FINOPS_PROVIDER (gemini|openai|anthropic)")
	cmd.Flags().StringVar(&model, "model", "", "Override FINOPS_MODEL")
	cmd.Flags().StringVar(&filePath, "file", "", "Attach a local CSV/TSV/JSON/XLSX/Parquet billing file")
	cmd.Flags().BoolVar(&useDemo, "demo", false, "Attach the built-in synthetic GCP FOCUS datasets (monthly and daily)")
	return cmd
}

// newAnalyzeCmd runs the analyzers without a model, for scripts, cron and CI.
func newAnalyzeCmd() *cobra.Command {
	var filePath string
	var useDemo bool
	const session = "cli-analyze"

	service := func() (*costdata.Service, error) {
		store := uploads.NewStore()
		if useDemo && filePath != "" {
			return nil, fmt.Errorf("use either --demo or --file")
		}
		switch {
		case useDemo:
			_, err := store.Add(session, "gcp-focus-daily-sample.csv", demodata.FocusDailySampleCSV)
			return &costdata.Service{Uploads: store}, err
		case filePath != "":
			raw, err := os.ReadFile(filePath)
			if err != nil {
				return nil, err
			}
			_, err = store.Add(session, filePath, raw)
			return &costdata.Service{Uploads: store}, err
		}
		export, err := liveExport(agent.ConfigFromEnv())
		if err != nil {
			return nil, err
		}
		if export == nil {
			return nil, fmt.Errorf("nothing to analyze: pass --file or --demo, or set FINOPS_BILLING_TABLE and FINOPS_BQ_PROJECT")
		}
		return &costdata.Service{Uploads: store, Export: export}, nil
	}
	print := func(v any) error {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(v)
	}

	root := &cobra.Command{Use: "analyze", Short: "Run a deterministic cost analysis without an LLM and print JSON"}
	root.PersistentFlags().StringVar(&filePath, "file", "", "Billing file (CSV/TSV/JSON/XLSX/Parquet); default is the configured BigQuery export")
	root.PersistentFlags().BoolVar(&useDemo, "demo", false, "Use the built-in synthetic daily dataset")

	var anomalyIn costdata.AnomalyInput
	anomalies := &cobra.Command{
		Use: "anomalies", Short: "Find cost spikes on the newest complete day", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, err := service()
			if err != nil {
				return err
			}
			out, err := svc.Anomalies(cmd.Context(), session, anomalyIn)
			if err != nil {
				return err
			}
			return print(out)
		},
	}
	anomalies.Flags().StringVar(&anomalyIn.Date, "date", "", "Day to evaluate (YYYY-MM-DD)")
	anomalies.Flags().StringSliceVar(&anomalyIn.Dimensions, "dimensions", nil, "resource,sku,project,service,region,label:<key>")
	anomalies.Flags().IntVar(&anomalyIn.BaselineDays, "baseline-days", 0, "Baseline length (default 28)")
	anomalies.Flags().Float64Var(&anomalyIn.MinDelta, "min-delta", 0, "Smallest change to report (default 5)")
	anomalies.Flags().StringSliceVar(&anomalyIn.ProjectIDs, "projects", nil, "Only these project IDs")

	var allocationIn costdata.AllocationInput
	allocation := &cobra.Command{
		Use: "allocation", Short: "Attribute spend to owners by label", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, err := service()
			if err != nil {
				return err
			}
			out, err := svc.Allocation(cmd.Context(), session, allocationIn)
			if err != nil {
				return err
			}
			return print(out)
		},
	}
	allocation.Flags().StringVar(&allocationIn.LabelKey, "label", "", "Ownership label (default team)")
	allocation.Flags().IntVar(&allocationIn.Days, "days", 0, "Trailing days, BigQuery only (default 30)")
	allocation.Flags().StringSliceVar(&allocationIn.ProjectIDs, "projects", nil, "Only these project IDs")

	var breakdownIn costdata.BreakdownInput
	breakdown := &cobra.Command{
		Use: "breakdown", Short: "Split spend by service, project, SKU, day or label", Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			svc, err := service()
			if err != nil {
				return err
			}
			out, err := svc.Breakdown(cmd.Context(), session, breakdownIn)
			if err != nil {
				return err
			}
			return print(out)
		},
	}
	breakdown.Flags().StringSliceVar(&breakdownIn.GroupBy, "by", nil, "One to three of service,project,sku,region,resource,day,month,charge_type,label:<key> (default service)")
	breakdown.Flags().IntVar(&breakdownIn.Days, "days", 0, "Trailing days (default 30, or the whole file)")
	breakdown.Flags().StringVar(&breakdownIn.StartDate, "start", "", "First day (YYYY-MM-DD)")
	breakdown.Flags().StringVar(&breakdownIn.EndDate, "end", "", "Last day (YYYY-MM-DD)")
	breakdown.Flags().BoolVar(&breakdownIn.Compare, "compare", false, "Compare with the previous period of the same length")
	breakdown.Flags().IntVar(&breakdownIn.Limit, "limit", 0, "Groups to list (default 25)")
	breakdown.Flags().StringSliceVar(&breakdownIn.ProjectIDs, "projects", nil, "Only these project IDs")

	root.AddCommand(breakdown, anomalies, allocation)
	return root
}
