package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// A protocol either has a client or is refused at start, never at the first
// request.
func TestEveryProtocolHasAClientOrIsRefusedAtStart(t *testing.T) {
	t.Parallel()
	for protocol, settings := range map[string]string{
		config.ProtocolOpenAI:    "",
		config.ProtocolAzure:     "",
		config.ProtocolAnthropic: "",
		config.ProtocolResponses: "",
		config.ProtocolGemini:    "",
		config.ProtocolVertex:    ", project: p, location: global",
		config.ProtocolBedrock:   ", region: us-east-1",
	} {
		t.Run(protocol, func(t *testing.T) {
			t.Parallel()
			repoDir, homeDir := newSpacingRepo(t, "http://127.0.0.1:1")
			path := filepath.Join(homeDir, "config.yaml")
			src, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			other := "providers:\n  other: {protocol: " + protocol + ", base_url: 'https://x.example', api_key_env: K" + settings + "}\n"
			if err := os.WriteFile(path, []byte(strings.Replace(string(src), "providers:\n", other, 1)), 0o600); err != nil {
				t.Fatal(err)
			}
			a, err := newApp(cliOptions{HomeDir: homeDir, CWD: repoDir})
			if _, spoken := protocolClients[protocol]; !spoken {
				if err == nil || !strings.Contains(err.Error(), "providers.other.protocol: this version of kode does not speak "+protocol+" yet, only ") {
					t.Fatalf("err = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := a.Close(); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestSetupChecksOnlyKeysOfTheOpenAIProtocol(t *testing.T) {
	t.Parallel()
	current := config.ProviderConfig{Protocol: config.ProtocolAzure, BaseURL: "https://r.openai.azure.com/"}
	models := &fakeModelsEndpoint{accept: "sk-good"}
	key := config.NewSecret("sk-other")
	if got := checkSetupKey(context.Background(), current, models, "https://r.openai.azure.com", key); got.Rejected || got.Detail == "" || len(models.calls()) != 0 {
		t.Errorf("the current Azure provider: %+v after %q", got, models.calls())
	}
	if got := checkSetupKey(context.Background(), current, models, "https://api.openai.com/v1", key); got != (ui.KeyCheck{Rejected: true, Detail: "HTTP 401"}) {
		t.Errorf("a new provider: %+v", got)
	}
}

// The endpoint marks the state of its answers with the protocol, so that a
// provider never gets that of another.
func TestProviderEndpointKnowsItsProtocol(t *testing.T) {
	t.Parallel()
	p := config.ProviderConfig{
		Protocol: config.ProtocolGemini, BaseURL: "https://x.example", APIKey: config.NewSecret("k"), APIKeyEnv: "K", IdleTimeout: config.Duration(time.Second),
	}
	want := stream.Endpoint{Protocol: config.ProtocolGemini, BaseURL: "https://x.example", APIKey: config.NewSecret("k"), APIKeyEnv: "K", IdleTimeout: time.Second}
	if got := providerEndpoint(p, nil); got != want {
		t.Errorf("endpoint = %+v, want %+v", got, want)
	}
}
