---
name: gcp-waf-cost-optimization
description: Google Cloud Well-Architected Framework Cost Optimization pillar playbook covering Inform, Optimize, and Operate phases, CUDs, SUDs, Spot VMs, Recommender/Active Assist, Storage Insights, Network Tiers, and FinOps maturity scoring.
---

# Google Cloud FinOps & WAF Cost Optimization Playbook

Use this playbook when analyzing Google Cloud costs, estimating architectures, scoring FinOps maturity, or recommending optimizations.

## 1. FinOps Lifecycle (Inform -> Optimize -> Operate)
- **Inform (Visibility & Allocation):** Enforce mandatory resource labels (`env`, `team`, `app`, `cost_center`), organize under Resource Manager (Org -> Folders -> Projects), enable BigQuery Billing Export (Standard/Detailed + FOCUS 1.0), use Cloud Billing reports for console visibility and Looker Studio for cross-team dashboards, and configure Cloud Billing Budgets + alerts per project/BU.
- **Optimize (Rates & Usage):**
  - **Compute Engine:** Match steady-state baselines with **Committed Use Discounts (CUDs)** (resource-based or spend-based); verify automatic **Sustained Use Discounts (SUDs)** for uncommitted workloads; use **Spot VMs** for fault-tolerant / batch / stateless jobs; apply Active Assist Recommender rightsizing.
  - **Idle / Zombie Hygiene:** Detect unattached Persistent Disks, unused static external IPs, expired snapshots, and idle VMs / Cloud SQL instances via Cloud Asset Inventory & Recommender. Never auto-delete: produce reviewable Terraform or `gcloud` scripts.
  - **Managed Databases (Cloud SQL / AlloyDB):** Rightsize vCPU/RAM from Cloud Monitoring metrics; restrict High Availability (HA) to production environments (avoid 2x cost in dev/staging); enforce backup retention policies.
  - **Cloud Storage:** Inspect access patterns with **Storage Insights** before creating **Lifecycle Policies** (Standard -> Nearline -> Coldline -> Archive) and account for retrieval fees and minimum storage durations.
  - **Networking & Egress:** Keep compute and data in the same region to eliminate inter-region transfer; use **Cloud CDN** to reduce origin egress; evaluate **Standard Network Service Tier** vs Premium Tier for latency-tolerant traffic; use **Cloud Interconnect / Direct Peering** for high-volume hybrid egress.
  - **Serverless / Managed First:** Prefer Cloud Run, Cloud Run Jobs, and GKE Autopilot for variable workloads to avoid idle capacity.
- **Operate (Continuous Governance):** Enforce guardrails via Organization Policy constraints (allowed regions, machine families), billing quotas, scheduled anomaly/budget watches, and unit economics (cost per request / tenant / token).

## 2. AI / Vertex AI FinOps
- Track Vertex AI & Gemini spend by model, region, and `team`/`app` labels.
- Distinguish pay-per-token on-demand vs **Provisioned Throughput** commitments; use context caching and batch prediction (50% discount) for high-volume non-interactive jobs; route simpler tasks to Flash-tier models.

## 3. Evidence & Honesty Rules
- **Unknown is not zero:** Never score an unchecked FinOps capability as `0` — mark it `Not assessed`.
- **Separate data types:** Clearly distinguish billed actuals, forecasts, budgets, list prices from Cloud Billing Catalog API, and estimates.
- **Activity is not automatic savings:** Explain trade-offs, HA/SLA impacts, and retrieval/migration fees before claiming net savings.
