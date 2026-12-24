# Cloud Run behind Identity-Aware Proxy

IAP signs users in before a request reaches the service. The agent then checks the signed
`X-Goog-Iap-Jwt-Assertion` header itself, so a wrong ingress or IAM setting does not expose data.

## Build

Pin a release tag and its commit. Do not build from a branch.

```bash
docker build -f deploy/Dockerfile --build-arg VERSION=v0.1.3 -t IMAGE .
```

The container listens on port 8080 and runs as a non-root user.

## Service settings

| Setting | Value | Why |
|---|---|---|
| IAP | On, directly on the service | No load balancer needed |
| Max instances | 1 | Chat history, uploads and reports are kept in memory |
| Memory | 2 GiB | Uploaded files (up to about 400 MB in total) and price lists are kept in memory |
| Request timeout | 600 s | One answer can take several tool calls |
| Service account | A dedicated one | Do not use the default compute account |

A new revision or a scale to zero clears chat history and files.

## Environment

```bash
FINOPS_IAP_AUDIENCE=/projects/PROJECT_NUMBER/locations/REGION/services/SERVICE_NAME
FINOPS_BILLING_TABLE=billing-project.dataset.gcp_billing_export_resource_v1_XXXXXX_XXXXXX_XXXXXX
FINOPS_BQ_PROJECT=runtime-project
FINOPS_BQ_LOCATION=EU                  # location of the billing dataset
FINOPS_BQ_MAX_BYTES_BILLED=5368709120  # cap for one query
GOOGLE_GENAI_USE_VERTEXAI=true
GOOGLE_CLOUD_PROJECT=runtime-project
GOOGLE_CLOUD_LOCATION=europe-west2     # see the data residency section in the README
FINOPS_MODEL=gemini-3.5-flash
```

`PROJECT_NUMBER` is the number, not the project ID. With a wrong format the server does not start;
with a wrong value every request gets 401.

## Access

| Who | Role | Where |
|---|---|---|
| Runtime service account | `roles/bigquery.jobUser`, `roles/aiplatform.user` | Runtime project |
| Runtime service account | `roles/bigquery.dataViewer` | Billing dataset only |
| IAP service agent `service-PROJECT_NUMBER@gcp-sa-iap.iam.gserviceaccount.com` | `roles/run.invoker` | The service |
| Users (a group) | `roles/iap.httpsResourceAccessor` | IAP policy of the service |

Everyone with access can read all costs in the export. Use the group that may already see billing data.

APIs in the runtime project: `run`, `iap`, `artifactregistry`, `cloudbuild`, `aiplatform`, `bigquery`,
`cloudbilling` (list prices).

## Cost limits

- Each user can send about 60 chat messages and 600 MCP requests an hour. The numbers are in `internal/web/limits.go`.
- One query is capped by `FINOPS_BQ_MAX_BYTES_BILLED`. Also set a BigQuery custom quota
  ("Query usage per day") on the runtime project: it is the only cap on the daily total.
- Set a budget alert on the runtime project for model usage.

## Check

- `/healthz` answers inside the container without a sign-in, and shows only version, provider and model.
- Open the service URL as an allowed user and run "Spend by Service". Compare the total with a direct query.
- Open it as a user outside the group: IAP must refuse.
