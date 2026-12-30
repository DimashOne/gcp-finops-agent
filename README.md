# gcp-finops-agent

Open-source, **Go-first** AI FinOps & InfraOps agent for Google Cloud Platform — built as a single binary with `google.golang.org/adk/v2`, multi-provider LLMs (**Gemini AI Studio / Vertex AI**, **OpenAI**, **Anthropic**), an embedded Web UI, headless CLI, and an official Go SDK **MCP server**.

## Key Features

- **Single Go binary, 4 entrypoints:**
  - `gcp-finops serve` — embedded Web UI with SSE streaming, live Evidence Panel, inline ECharts, file upload, 1-click Demo FOCUS dataset, and Streamable HTTP MCP at `/mcp`.
  - `gcp-finops mcp` — Model Context Protocol server (`stdio` or Streamable HTTP) for IDEs and coding agents.
  - `gcp-finops ask "<question>"` — headless CLI for scripts and CI/CD FinOps checks.
  - `gcp-finops analyze breakdown|anomalies|allocation` — the same analyzers without an LLM, JSON output for cron and CI.
- **Deterministic cost analyzers** (Go code computes every figure; the model only explains it):
  - `analyze_cost_breakdown` — total spend by up to three of service, project, SKU, region, resource, day, month, charge type, or label, with an optional comparison to the period before. Groups add up to the total.
  - `analyze_cost_anomalies` — spikes against a 28-day baseline and the same weekday a week earlier, reported once at the most specific scope.
  - `analyze_cost_allocation` — showback by label with explicit unallocated cost, label coverage, and inconsistent spellings.
  - Data comes from an uploaded file or a live Cloud Billing BigQuery export. Every result carries a status (`ready`, `partial`, `unavailable`), period, currency, and source.
- **Multi-provider LLM via `adk-go` v2:**
  - Default: **Gemini** (`gemini-3.8-flash` via AI Studio `GOOGLE_API_KEY`, or **Vertex AI** via `GOOGLE_GENAI_USE_VERTEXAI=true`).
  - **OpenAI** (`FINOPS_PROVIDER=openai`, Responses or Chat Completions API, optional `OPENAI_BASE_URL`).
  - **Anthropic** (`FINOPS_PROVIDER=anthropic`, direct API or Vertex AI backend).
- **No-login FinOps tools ready out of the box:**
  - `query_pricing_catalog` — live Google Cloud Billing Catalog API v1 list prices (On-Demand, Spot/Preemptible, 1Y/3Y CUDs). Uses `GCP_BILLING_API_KEY`, or Application Default Credentials when it is empty; the Cloud Billing API must be enabled in that project.
  - `query_uploaded_file` — session-isolated query engine over uploaded **CSV, TSV, JSON/NDJSON, XLSX, and Parquet** billing/FOCUS exports (filtering, `group_by`, `sum`/`avg`/`min`/`max`/`count`, sorting).
  - `eval_cel` — sandboxed `cel-go` deterministic math and cropping (`sum`, `avg`, `round2`).
  - `render_chart` — interactive ECharts (`bar`, `horizontal_bar`, `line`, `pie`, `treemap`).
  - `generate_script` — downloadable, non-executable Terraform (`.tf`), `gcloud` (`.sh`), or Kubernetes (`.yaml`) remediation scripts.
  - `generate_data_report` — downloadable multi-sheet **XLSX** (with Notes sheet) and **CSV** reports.
  - Embedded Google Cloud FinOps skills (`cost-anomaly-detection`, `cost-allocation`, `gcp-waf-cost-optimization`, `gke-finops`) served via `adk/v2/tool/skilltoolset`.
- **Deterministic safety guardrails (`internal/policy`):**
  - `DELETE` HTTP methods are blocked unconditionally in Go code.
  - GCP API host allowlist, HTTPS enforcement and path-traversal checks.
  - BigQuery runs fixed query templates only. Each one is dry-run first, must be reported as `SELECT`, and must fit the `MaximumBytesBilled` cap.
  - The HTTP server has no login of its own. It serves live billing data only on a loopback address, or behind Identity-Aware Proxy with `FINOPS_IAP_AUDIENCE` set. Then every request needs a valid signed IAP assertion, and files, reports and chat history belong to the signed-in user. Cross-origin writes are rejected, and on a loopback address also DNS-rebinding requests.
  - `--allow-unauthenticated` opens a server without live data to everyone who can reach it, and they use the model at your cost. Limits then count per address. Use it only in a trusted network.

## Quick Start

```bash
git clone https://github.com/DimashOne/gcp-finops-agent && cd gcp-finops-agent
# Or OPENAI_API_KEY / ANTHROPIC_API_KEY; all settings are in .env.example
export GOOGLE_API_KEY="your-key"

make build
./bin/gcp-finops serve
# Open http://127.0.0.1:8080
```

### Headless CLI Example

```bash
./bin/gcp-finops ask --demo "Summarize total BilledCost by ServiceName and list the top 3 waste opportunities."
```

### Analyze Without an LLM

```bash
./bin/gcp-finops analyze breakdown --demo --by service,project
./bin/gcp-finops analyze anomalies --demo
./bin/gcp-finops analyze allocation --file billing.csv --label cost-center
```

### Live Billing Export (read-only)

Needs a standard or detailed usage cost export. The credentials need `roles/bigquery.jobUser` on the query project and `roles/bigquery.dataViewer` on the billing dataset.

```bash
gcloud auth application-default login
export FINOPS_BILLING_TABLE="my-billing-project.billing.gcp_billing_export_resource_v1_XXXXXX_XXXXXX_XXXXXX"
export FINOPS_BQ_PROJECT="my-query-project"   # runs and pays for the queries
./bin/gcp-finops analyze anomalies
```

A copy of the export, such as `gcp_billing_export_v1_XXXXXX_XXXXXX_XXXXXX_history`, also works. Partition it by `usage_start_time` to keep queries cheap. The agent does not remove duplicate rows from a copy, so compare its totals with the original.

### Run on Cloud Run Behind IAP

See [docs/cloud-run.md](docs/cloud-run.md) for the settings and IAM roles.

### Vertex AI Location and Data Residency

The agent sends billing figures, project IDs and resource names to the model. The default location `global` gives no guarantee about where they are processed. If that matters, set a region or multi-region that serves your model, for example:

```bash
export GOOGLE_GENAI_USE_VERTEXAI=true
export GOOGLE_CLOUD_PROJECT="my-gcp-project"
export GOOGLE_CLOUD_LOCATION="eu"            # EU member states only; the UK is not included
export FINOPS_MODEL="gemini-3.8-flash"
```

See [data residency by model](https://docs.cloud.google.com/gemini/platform/resources/data-residency).

### MCP Server Example (stdio)

```bash
./bin/gcp-finops mcp --transport stdio
```

## Roadmap

- **Phase 0 (Implemented):** Single Go binary, multi-provider ADK runtime (Gemini / OpenAI / Anthropic), public Cloud Billing Catalog pricing, multi-format FOCUS/billing upload query engine, sandboxed `cel-go`, ECharts + Terraform/gcloud/XLSX artifacts, embedded WAF & GKE FinOps skills, Web UI + Evidence Panel, MCP server.
- **Phase 1 (In progress):** Live read-only GCP connectors.
  - Done: breakdown, anomaly and allocation analyzers, BigQuery standard/detailed billing export via ADC (checked against a real export: totals match a direct query).
  - Next: Recommender, Cloud Asset Inventory, Cloud Monitoring, Cloud Billing Budgets, FOCUS export, GKE cost allocation, OAuth2 PKCE.
- **Phase 2:** Executive deliverables (CFO HTML slide decks, FinOps Maturity assessment) + safe Human-in-the-Loop write actions (`RequireConfirmation` in `adk-go`, no-`DELETE`).
- **Phase 3:** Live FinOps eval harness (`adk/v2/eval` + golden FOCUS test suites).

## How costs are calculated

- Net cost is `cost` plus the sum of `credits.amount`, computed for each billing row.
- Cost details can arrive late, so live analysis stops two Pacific days back.
- A scope needs at least 7 days of history to be checked for spikes. Tax and adjustments are not checked.
- Cost is attributed per billing row. A label changed in mid-period splits the cost.
- `cost-center`, `cost_center` and `CostCenter` count as one label key.
- The native FOCUS export is not read live yet. FOCUS files can be uploaded.

## Good to know

- The text is written by an AI model and can have small mistakes. The figures in tool results are computed in code: if the text and a table do not match, check the evidence panel or run the matching `analyze` command.
- Every open page is its own chat, and a reload starts a new one. Uploaded files are shared by all pages of one browser.
- Behind Identity-Aware Proxy, one person can have two answers running at once and send about 60 questions an hour. Other people are not affected.
- An uploaded file can have up to 25 MiB. Parquet files need Snappy, Gzip or Zstandard compression, or none.
- Chats, files and reports are kept in memory for up to a day. A restart removes them.

## License

Copyright 2026 gcp-finops-agent contributors. Licensed under the Apache License 2.0, see [LICENSE](LICENSE).
Parts of the code are used under the MIT License, see [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md).
