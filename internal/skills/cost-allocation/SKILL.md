---
name: cost-allocation
description: Showback for Google Cloud by label. Use for "who owns this spend", "cost by team", chargeback preparation, label coverage, and finding spend without an owner. Covers running analyze_cost_allocation and reporting unallocated cost honestly.
---

# Cost allocation

## 1. Run
Call `analyze_cost_allocation` with the label that names the owner (`team` by default). Run it again for `env` or `cost-center` if the user needs that view.

## 2. Read the result
- `allocated + unallocated + unowned_non_usage = total`.
- `unallocated` has no value for the requested label. Never spread it over the owners. If the user asks for a split of shared cost, state the rule (proportional, even, fixed or usage-based) and show it separately.
- `unlabeled` is the part of `unallocated` with no labels at all: this is the labeling backlog.
- `unowned_non_usage` is tax and adjustments.
- `label_hygiene` lists owners spelled several ways. Totals already merge them; the labels still need fixing.

## 3. Google Cloud specifics
- Labels apply from the moment they are set. They do not change past cost.
- Project labels and resource labels are separate; this analysis reads resource labels. Project-level ownership may still exist, so check before calling spend ownerless.
- GKE needs cost allocation enabled to show namespaces and workloads.

## 4. Report
Status and period first. Then a table of owners with cost and share, with the unallocated row always visible, then the top resources to label. Below about 95% coverage, recommend showback only, not chargeback. For fixes, offer a Terraform or gcloud script through `generate_script`; never claim to have changed labels.
