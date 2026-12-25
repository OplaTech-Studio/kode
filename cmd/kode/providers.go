package main

import (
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

type providerClient interface {
	llm.Client
	llm.ModelLister
}

// protocolClients makes the model client of each protocol the config takes.
var protocolClients = map[string]func(stream.Endpoint, config.ProviderConfig) providerClient{
	config.ProtocolOpenAI:    newOpenAIClient,
	config.ProtocolAzure:     newOpenAIClient,
	config.ProtocolDeepSeek:  newOpenAIClient,
	config.ProtocolResponses: newResponsesClient,
	config.ProtocolAnthropic: newAnthropicClient,
	config.ProtocolGemini:    newGeminiClient,
	config.ProtocolVertex:    newGeminiClient,
	config.ProtocolBedrock:   newBedrockClient,
}

func newOpenAIClient(e stream.Endpoint, p config.ProviderConfig) providerClient {
	return openai.NewClient(openai.Options{
		Endpoint:      e,
		SendReasoning: p.SendReasoning == "always",
		CacheMode:     llm.CacheMode(p.CacheMode),
		APIVersion:    p.APIVersion,
	})
}

func newResponsesClient(e stream.Endpoint, p config.ProviderConfig) providerClient {
	return responses.NewClient(responses.Options{Endpoint: e, CacheMode: llm.CacheMode(p.CacheMode)})
}

func newAnthropicClient(e stream.Endpoint, p config.ProviderConfig) providerClient {
	return anthropic.NewClient(e, llm.CacheMode(p.CacheMode))
}

func newGeminiClient(e stream.Endpoint, p config.ProviderConfig) providerClient {
	return gemini.NewClient(gemini.Options{Endpoint: e, Project: p.Project, Location: p.Location})
}

func newBedrockClient(e stream.Endpoint, p config.ProviderConfig) providerClient {
	return bedrock.NewClient(bedrock.Options{Endpoint: e, AWS: p.AWS, Region: p.Region, CacheMode: llm.CacheMode(p.CacheMode)})
}

// buildProviderClients makes the clients of all configured providers.
func buildProviderClients(cfg config.Config, chatGPT *signin.ChatGPT) (map[string]*httpclient.Client, map[string]llm.Client) {
	httpClients := make(map[string]*httpclient.Client, len(cfg.Providers))
	llmClients := make(map[string]llm.Client, len(cfg.Providers))
	for name, prov := range cfg.Providers {
		hc := httpclient.New(
			httpclient.WithTransport(httpclient.DefaultTransport(prov.Timeout.Std())),
		)
		httpClients[name] = hc
		llmClients[name] = newProviderClient(prov, hc, chatGPT)
	}
	return httpClients, llmClients
}

// newProviderClient makes the client that speaks the protocol of p.
func newProviderClient(p config.ProviderConfig, hc *httpclient.Client, chatGPT *signin.ChatGPT) providerClient {
	endpoint := providerEndpoint(p, hc)
	if p.SignIn == config.SignInChatGPT {
		return responses.NewClient(responses.Options{Endpoint: endpoint, CacheMode: llm.CacheMode(p.CacheMode), SubscriptionToken: chatGPT.Token})
	}
	return protocolClients[p.Protocol](endpoint, p)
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
