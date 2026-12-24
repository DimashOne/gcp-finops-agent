package agent

import (
	"cmp"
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

func env(name string) string { return strings.TrimSpace(os.Getenv(name)) }

// ConfigFromEnv loads configuration with Gemini as the default provider.
func ConfigFromEnv() Config {
	provider := cmp.Or(Provider(strings.ToLower(env("FINOPS_PROVIDER"))), ProviderGemini)
	bqMax := policy.DefaultBQMaxBytesBilled
	if raw := env("FINOPS_BQ_MAX_BYTES_BILLED"); raw != "" {
		if parsed, err := strconv.ParseInt(raw, 10, 64); err == nil && parsed > 0 {
			bqMax = parsed
		}
	}

	return Config{
		Provider:         provider,
		Model:            cmp.Or(env("FINOPS_MODEL"), DefaultModel(provider)),
		GoogleAPIKey:     cmp.Or(env("GOOGLE_API_KEY"), env("GEMINI_API_KEY")),
		UseVertexAI:      strings.EqualFold(env("GOOGLE_GENAI_USE_VERTEXAI"), "true"),
		GCPProject:       env("GOOGLE_CLOUD_PROJECT"),
		GCPLocation:      cmp.Or(env("GOOGLE_CLOUD_LOCATION"), "global"),
		OpenAIAPIKey:     env("OPENAI_API_KEY"),
		OpenAIBaseURL:    env("OPENAI_BASE_URL"),
		OpenAIAPI:        strings.ToLower(env("FINOPS_OPENAI_API")),
		AnthropicAPIKey:  env("ANTHROPIC_API_KEY"),
		AnthropicBackend: strings.ToLower(env("FINOPS_ANTHROPIC_BACKEND")),
		GCPBillingAPIKey: env("GCP_BILLING_API_KEY"),
		IAPAudience:      env("FINOPS_IAP_AUDIENCE"),
		BQMaxBytesBilled: bqMax,
		BillingTable:     env("FINOPS_BILLING_TABLE"),
		BQJobProject:     env("FINOPS_BQ_PROJECT"),
		BQLocation:       env("FINOPS_BQ_LOCATION"),
	}
}

// WithModel applies command-line overrides. A new provider without a model gets its default model.
func (c Config) WithModel(provider, model string) Config {
	if provider != "" {
		c.Provider = Provider(provider)
		c.Model = DefaultModel(c.Provider)
	}
	if model != "" {
		c.Model = model
	}
	return c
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
