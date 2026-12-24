package main

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/httpclient"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/llm/anthropic"
	"github.com/OplaTech-Studio/kode/internal/llm/bedrock"
	"github.com/OplaTech-Studio/kode/internal/llm/gemini"
	"github.com/OplaTech-Studio/kode/internal/llm/openai"
	"github.com/OplaTech-Studio/kode/internal/llm/responses"
	"github.com/OplaTech-Studio/kode/internal/llm/stream"
	"github.com/OplaTech-Studio/kode/internal/signin"
)

// protocolClients makes the model client of each protocol kode speaks.
var protocolClients = map[string]func(stream.Endpoint, config.ProviderConfig) llm.Client{
	config.ProtocolOpenAI:    newOpenAIClient,
	config.ProtocolAzure:     newOpenAIClient,
	config.ProtocolResponses: newResponsesClient,
	config.ProtocolAnthropic: newAnthropicClient,
	config.ProtocolGemini:    newGeminiClient,
	config.ProtocolVertex:    newGeminiClient,
	config.ProtocolBedrock:   newBedrockClient,
}

func newOpenAIClient(e stream.Endpoint, p config.ProviderConfig) llm.Client {
	return openai.NewClient(openai.Options{
		Endpoint:      e,
		SendReasoning: p.SendReasoning == "always",
		CacheMode:     llm.CacheMode(p.CacheMode),
		APIVersion:    p.APIVersion,
	})
}

func newResponsesClient(e stream.Endpoint, p config.ProviderConfig) llm.Client {
	return responses.NewClient(responses.Options{Endpoint: e, CacheMode: llm.CacheMode(p.CacheMode)})
}

func newAnthropicClient(e stream.Endpoint, _ config.ProviderConfig) llm.Client {
	return anthropic.NewClient(e)
}

func newGeminiClient(e stream.Endpoint, p config.ProviderConfig) llm.Client {
	return gemini.NewClient(gemini.Options{Endpoint: e, Project: p.Project, Location: p.Location})
}

func newBedrockClient(e stream.Endpoint, p config.ProviderConfig) llm.Client {
	return bedrock.NewClient(bedrock.Options{Endpoint: e, AWS: p.AWS, Region: p.Region, CacheMode: llm.CacheMode(p.CacheMode)})
}

// buildProviderClients makes the clients of all configured providers. One whose
// protocol has no client yet is an error, so that kode says so when it loads
// the config and not in the middle of a session.
func buildProviderClients(cfg config.Config, chatGPT *signin.ChatGPT) (map[string]*httpclient.Client, map[string]llm.Client, error) {
	httpClients := make(map[string]*httpclient.Client, len(cfg.Providers))
	llmClients := make(map[string]llm.Client, len(cfg.Providers))
	for name, prov := range cfg.Providers {
		newClient, ok := protocolClients[prov.Protocol]
		if !ok {
			return nil, nil, fmt.Errorf("invalid config: providers.%s.protocol: this version of kode does not speak %s yet, only %s",
				name, prov.Protocol, strings.Join(slices.Sorted(maps.Keys(protocolClients)), ", "))
		}
		hc := httpclient.New(
			httpclient.WithTransport(httpclient.DefaultTransport(prov.Timeout.Std())),
		)
		httpClients[name] = hc
		endpoint := providerEndpoint(prov, hc)
		if prov.SignIn == config.SignInChatGPT {
			llmClients[name] = responses.NewClient(responses.Options{Endpoint: endpoint, CacheMode: llm.CacheMode(prov.CacheMode), SubscriptionToken: chatGPT.Token})
			continue
		}
		llmClients[name] = newClient(endpoint, prov)
	}
	return httpClients, llmClients, nil
}

func providerEndpoint(p config.ProviderConfig, hc *httpclient.Client) stream.Endpoint {
	return stream.Endpoint{
		Protocol:    p.Protocol,
		BaseURL:     p.BaseURL,
		APIKey:      p.APIKey,
		APIKeyEnv:   p.APIKeyEnv,
		HTTPClient:  hc,
		IdleTimeout: p.IdleTimeout.Std(),
	}
}
