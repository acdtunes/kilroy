package main

import (
	"strings"
	"testing"

	"github.com/danshapiro/kilroy/internal/attractor/engine"
)

// TestProviderDetectionMessage_GatesWarningOnAllCLIBackends asserts the
// regression fixed here: when run.yaml configures every provider with
// backend=cli (Max-plan / OAuth users with no API keys in env), kilroy must
// NOT emit "no providers auto-detected from environment". The misleading
// warning regressed via the kilroy subtree merge that brought in the unconditional
// stderr emission without wiring runConfigUsesCLIProviders into the gate.
func TestProviderDetectionMessage_GatesWarningOnAllCLIBackends(t *testing.T) {
	type providerSpec struct {
		key     string
		backend engine.BackendKind
	}
	tests := []struct {
		name            string
		providers       []providerSpec
		detected        []engine.DetectedProvider
		wantEmit        bool
		wantContains    []string
		wantNotContains []string
	}{
		{
			name: "all-cli-configured-empty-env-suppresses-warning",
			providers: []providerSpec{
				{"anthropic", engine.BackendCLI},
				{"openai", engine.BackendCLI},
			},
			detected:        nil,
			wantEmit:        false,
			wantNotContains: []string{"no providers auto-detected"},
		},
		{
			name:         "no-providers-configured-empty-env-emits-original-warning",
			providers:    nil,
			detected:     nil,
			wantEmit:     true,
			wantContains: []string{"no providers auto-detected", "API key env vars"},
		},
		{
			name: "api-backend-configured-empty-env-still-warns",
			providers: []providerSpec{
				{"anthropic", engine.BackendAPI},
			},
			detected:     nil,
			wantEmit:     true,
			wantContains: []string{"no providers auto-detected"},
		},
		{
			name: "mixed-cli-and-api-backends-empty-env-warns-actionably",
			providers: []providerSpec{
				{"anthropic", engine.BackendCLI},
				{"openai", engine.BackendAPI},
			},
			detected: nil,
			wantEmit: true,
			// Actionable wording: name the provider(s) whose backend=api still
			// needs an env var, so the operator knows which one is missing
			// credentials rather than the blanket "set API key env vars for
			// your LLM providers" line.
			wantContains: []string{"openai"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &engine.RunConfigFile{}
			if tt.providers != nil {
				cfg.LLM.Providers = map[string]engine.ProviderConfig{}
				for _, p := range tt.providers {
					cfg.LLM.Providers[p.key] = engine.ProviderConfig{Backend: p.backend}
				}
			}

			msg, emit := providerDetectionMessage(cfg, tt.detected)
			if emit != tt.wantEmit {
				t.Fatalf("emit=%v want %v (msg=%q)", emit, tt.wantEmit, msg)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(msg, want) {
					t.Errorf("msg=%q missing %q", msg, want)
				}
			}
			for _, notWant := range tt.wantNotContains {
				if strings.Contains(msg, notWant) {
					t.Errorf("msg=%q must not contain %q", msg, notWant)
				}
			}
		})
	}
}
