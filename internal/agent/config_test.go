package agent

import (
	"testing"
)

func TestConfigValidateProviders(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		cfg     Config
		wantErr bool
	}{
		{
			name: "gemini ai studio valid",
			cfg:  Config{Provider: ProviderGemini, GoogleAPIKey: "test-key"},
		},
		{
			name: "gemini vertex valid",
			cfg:  Config{Provider: ProviderGemini, UseVertexAI: true, GCPProject: "my-proj", GCPLocation: "us-central1"},
		},
		{
			name:    "gemini missing credentials",
			cfg:     Config{Provider: ProviderGemini},
			wantErr: true,
		},
		{
			name: "openai valid",
			cfg:  Config{Provider: ProviderOpenAI, OpenAIAPIKey: "sk-test"},
		},
		{
			name:    "openai missing key",
			cfg:     Config{Provider: ProviderOpenAI},
			wantErr: true,
		},
		{
			name: "anthropic api valid",
			cfg:  Config{Provider: ProviderAnthropic, AnthropicAPIKey: "sk-ant-test"},
		},
		{
			name: "anthropic vertex valid",
			cfg:  Config{Provider: ProviderAnthropic, AnthropicBackend: "vertex", GCPProject: "my-proj"},
		},
		{
			name:    "unknown provider",
			cfg:     Config{Provider: "unknown"},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := tc.cfg.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got nil")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}
