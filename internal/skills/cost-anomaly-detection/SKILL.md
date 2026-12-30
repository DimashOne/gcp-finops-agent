---
name: cost-anomaly-detection
description: Find and explain Google Cloud cost spikes. Use for "did anything spike", "why did the bill jump", and scheduled cost checks. Covers running analyze_cost_anomalies, reading its data status, drilling down to a cause, and reporting without overstating the evidence.
---

# Cost anomaly detection

## 1. Detect
Call `analyze_cost_anomalies`. It applies all the rules; do not re-implement them or adjust its figures.
- It evaluates the newest complete day. Billing data arrives late, so the most recent days are left out.
- A scope spikes when the day exceeds mean + 3 standard deviations of the last 28 days, or is at least 1.5 times the same weekday a week earlier. The change must also be at least 5 in the billing currency.
- Each spike appears once, at its most specific scope. `excludes` names narrower findings already removed from a broader one. Do not add findings together.

## 2. Read the status first
- `unavailable`: nothing was checked. Say why. Monthly files cannot be used; ask for daily rows.
- `partial`: say what is missing before the findings. No finding in a scope listed in `history_gaps` does not prove that nothing happened.
- `history_gaps` lists only scopes that cost at least `min_delta`, sorted by cost on the evaluated day. Report large entries with `scored: false` as "new or short history, not scored", with their cost: this is where a new expensive resource appears.
- `scored: true` in a gap means the scope was checked, but against fewer days than the full baseline. Say "checked on N days of history", not "unscored" or "not evaluated".
- A resource ending in `/jobs/*` is all BigQuery jobs of that project together. Name the project; single jobs are not in this result.
- `ready` with no findings: "no anomalies on <evaluated_day>".

## 3. Look for the cause
Start with `top_changes`: it names the services (or projects) that moved the cost of a finding. Report them, and do not suggest a cause that they contradict. Then narrow one dimension at a time: day, service, resource, SKU, label.
| Pattern | Likely cause |
|---|---|
| Step on one resource | Resize, machine type change, new node pool |
| Ramp across many resources | Growth or a rollout |
| Cost up, usage flat | CUD expired, credits ran out, or price change |
| BigQuery jump | Unpartitioned scan or a new scheduled query |
| Network jump | Inter-region or internet egress |
| Back to baseline next day | One-off batch job |

Audit logs are not connected yet. Call these candidate causes and give the user the check that would confirm one. Never state a cause as fact from cost data alone. When nothing in the result points to a cause, write "cause unknown" and the check.

## 4. Report
One line with the evaluated day, the number of findings (`anomaly_count`) and the largest one, then a table: scope, cost, baseline, change, candidate cause. End with one prevention step, such as a budget alert, a BigQuery byte limit, or an owner label.
