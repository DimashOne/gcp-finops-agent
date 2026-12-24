package agent

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"gcp-finops-agent/internal/policy"
)

type Provider string

const (
	ProviderGemini    Provider = "gemini"
	ProviderOpenAI    Provider = "openai"
	ProviderAnthropic Provider = "anthropic"
)

type Config struct {
	Provider Provider
	Model    string

	// Gemini (AI Studio or Vertex AI)
	GoogleAPIKey string
	UseVertexAI  bool
	GCPProject   string
	GCPLocation  string

	// OpenAI (or OpenAI-compatible endpoint)
	OpenAIAPIKey  string
	OpenAIBaseURL string
	OpenAIAPI     string // "responses" | "chat_completions"

	// Anthropic (first-party API or Vertex AI)
	AnthropicAPIKey  string
	AnthropicBackend string // "anthropic" | "vertex"

	// Public Cloud Billing Catalog API key (optional)
	GCPBillingAPIKey string
	IAPAudience      string // set when Identity-Aware Proxy is in front of the server

	// Deterministic BigQuery safety cap
	BQMaxBytesBilled int64

	// Cloud Billing BigQuery export (optional). Both are explicit: the gcloud project is never used.
	BillingTable string // project.dataset.gcp_billing_export_v1_* or ..._resource_v1_*
	BQJobProject string // project that runs and pays for the queries
	BQLocation   string
}

// ConfigFromEnv loads configuration with Gemini as the default provider.
func ConfigFromEnv() Config {
	provider := Provider(strings.ToLower(strings.TrimSpace(os.Getenv("FINOPS_PROVIDER"))))
	if provider == "" {
		provider = ProviderGemini
	}

	modelName := strings.TrimSpace(os.Getenv("FINOPS_MODEL"))
	if modelName == "" {
		modelName = DefaultModel(provider)
	}

	googleKey := strings.TrimSpace(os.Getenv("GOOGLE_API_KEY"))
	if googleKey == "" {
		googleKey = strings.TrimSpace(os.Getenv("GEMINI_API_KEY"))
	}

	useVertex := strings.EqualFold(strings.TrimSpace(os.Getenv("GOOGLE_GENAI_USE_VERTEXAI")), "true")
	gcpLocation := strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_LOCATION"))
	if gcpLocation == "" {
		gcpLocation = "global"
	}

	bqMax := policy.DefaultBQMaxBytesBilled
	if raw := strings.TrimSpace(os.Getenv("FINOPS_BQ_MAX_BYTES_BILLED")); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			bqMax = parsed
		}
	}

	return Config{
		Provider:         provider,
		Model:            modelName,
		GoogleAPIKey:     googleKey,
		UseVertexAI:      useVertex,
		GCPProject:       strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT")),
		GCPLocation:      gcpLocation,
		OpenAIAPIKey:     strings.TrimSpace(os.Getenv("OPENAI_API_KEY")),
		OpenAIBaseURL:    strings.TrimSpace(os.Getenv("OPENAI_BASE_URL")),
		OpenAIAPI:        strings.ToLower(strings.TrimSpace(os.Getenv("FINOPS_OPENAI_API"))),
		AnthropicAPIKey:  strings.TrimSpace(os.Getenv("ANTHROPIC_API_KEY")),
		AnthropicBackend: strings.ToLower(strings.TrimSpace(os.Getenv("FINOPS_ANTHROPIC_BACKEND"))),
		GCPBillingAPIKey: strings.TrimSpace(os.Getenv("GCP_BILLING_API_KEY")),
		IAPAudience:      strings.TrimSpace(os.Getenv("FINOPS_IAP_AUDIENCE")),
		BQMaxBytesBilled: bqMax,
		BillingTable:     strings.TrimSpace(os.Getenv("FINOPS_BILLING_TABLE")),
		BQJobProject:     strings.TrimSpace(os.Getenv("FINOPS_BQ_PROJECT")),
		BQLocation:       strings.TrimSpace(os.Getenv("FINOPS_BQ_LOCATION")),
	}
}

func DefaultModel(p Provider) string {
	switch p {
	case ProviderOpenAI:
		return "gpt-6-luna"
	case ProviderAnthropic:
		return "claude-sonnet-5-6"
	default:
		return "gemini-3.8-flash"
	}
}

// Validate checks that provider selection and required credentials are coherent.
func (c Config) Validate() error {
	switch c.Provider {
	case ProviderGemini:
		if c.UseVertexAI {
			if c.GCPProject == "" {
				return fmt.Errorf("GOOGLE_CLOUD_PROJECT is required when GOOGLE_GENAI_USE_VERTEXAI=true")
			}
			return nil
		}
		if c.GoogleAPIKey == "" {
			return fmt.Errorf("set GOOGLE_API_KEY (AI Studio) or GOOGLE_GENAI_USE_VERTEXAI=true + GOOGLE_CLOUD_PROJECT (Vertex AI)")
		}
		return nil
	case ProviderOpenAI:
		if c.OpenAIAPIKey == "" {
			return fmt.Errorf("OPENAI_API_KEY is required when FINOPS_PROVIDER=openai")
		}
		return nil
	case ProviderAnthropic:
		if c.AnthropicBackend == "vertex" {
			if c.GCPProject == "" {
				return fmt.Errorf("GOOGLE_CLOUD_PROJECT is required when FINOPS_ANTHROPIC_BACKEND=vertex")
			}
			return nil
		}
		if c.AnthropicAPIKey == "" {
			return fmt.Errorf("ANTHROPIC_API_KEY is required when FINOPS_PROVIDER=anthropic")
		}
		return nil
	default:
		return fmt.Errorf("unsupported FINOPS_PROVIDER %q (allowed: gemini, openai, anthropic)", c.Provider)
	}
}
