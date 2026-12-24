package agent

import (
	"context"
	"fmt"

	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/anthropicmodel"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/model/openaimodel"
	"google.golang.org/genai"
)

func NewLLM(ctx context.Context, cfg Config) (model.LLM, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	modelName := cfg.Model
	if modelName == "" {
		modelName = DefaultModel(cfg.Provider)
	}

	switch cfg.Provider {
	case ProviderGemini:
		gcfg := &genai.ClientConfig{}
		if cfg.UseVertexAI {
			gcfg.Backend = genai.BackendVertexAI
			gcfg.Project = cfg.GCPProject
			gcfg.Location = cfg.GCPLocation
		} else {
			gcfg.Backend = genai.BackendGeminiAPI
			gcfg.APIKey = cfg.GoogleAPIKey
		}
		return gemini.NewModel(ctx, modelName, gcfg)

	case ProviderOpenAI:
		ocfg := &openaimodel.ClientConfig{
			APIKey:  cfg.OpenAIAPIKey,
			BaseURL: cfg.OpenAIBaseURL,
		}
		if cfg.OpenAIAPI == string(openaimodel.APIChatCompletions) {
			ocfg.API = openaimodel.APIChatCompletions
		} else {
			ocfg.API = openaimodel.APIResponses
		}
		return openaimodel.NewModel(ctx, modelName, ocfg)

	case ProviderAnthropic:
		acfg := anthropicmodel.ClientConfig{
			APIKey:   cfg.AnthropicAPIKey,
			Project:  cfg.GCPProject,
			Location: cfg.GCPLocation,
		}
		if cfg.AnthropicBackend == string(anthropicmodel.BackendVertex) {
			acfg.Backend = anthropicmodel.BackendVertex
		} else {
			acfg.Backend = anthropicmodel.BackendAnthropic
		}
		return anthropicmodel.NewModel(ctx, modelName, acfg)

	default:
		return nil, fmt.Errorf("unsupported provider %q", cfg.Provider)
	}
}
