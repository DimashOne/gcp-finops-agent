---
name: gke-finops
description: GKE cluster and workload FinOps playbook covering GKE Cost Allocation, Autopilot vs Standard, rightsizing requests/limits (VPA/HPA), Spot node pools, ComputeClasses, and GPU/AI workload optimization.
---

# GKE FinOps Optimization Playbook

Use this playbook for GKE cost analysis, Kubernetes workload rightsizing, and GPU cluster optimization.

## Key Checks
1. **Cost Allocation Visibility:** Verify GKE Cost Allocation is enabled so BigQuery billing exports break down costs by cluster, namespace, and Kubernetes label (`k8s-namespace`, `k8s-app`).
2. **Requests vs Actual Utilization:** Compare pod CPU/memory requests against p95 actual usage (`Cloud Monitoring` / `kubectl top`). Over-requested pods waste bin-packing capacity even when nodes look busy.
3. **Autopilot vs Standard:** Recommend GKE Autopilot when cluster utilization is low/spiky or platform ops overhead is high (pay per pod request); Standard when custom node tuning, specialized daemonsets, or aggressive bin-packing with Spot/CUDs yields better unit economics.
4. **Discount & Capacity Strategy:**
   - Baseline stateless/stateful pods -> **CUDs** (or Flexible CUDs) + right-sized machine families (e.g., E2/N4/C4/T2A ARM).
   - Fault-tolerant stateless/batch pods -> **Spot VMs** with PodDisruptionBudgets and graceful termination (`terminationGracePeriodSeconds`).
   - Use **GKE ComputeClasses** with fallback priorities (Spot -> On-Demand) for resilient cost savings.
5. **GPU / AI Workloads:** Avoid always-on idle GPU nodes; use scale-to-zero node pools, time-sharing / MIG for small inference models, or serverless Vertex AI MaaS endpoints when GPU utilization is < 40%.
6. **Remediation Output:** Provide ready-to-review Terraform (`google_container_node_pool`) or Kubernetes YAML patches (VPA / resource requests) via `generate_script`. Never delete clusters or workloads directly.
