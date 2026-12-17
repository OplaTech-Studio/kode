package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/agent"
	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
)

var testPNG = llm.Image{MediaType: "image/png", Data: []byte("\x89PNG\r\n\x1a\n-pixels-")}

func TestRunTurnWithImagesRefusesAModelWithoutVisionBeforeSending(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{}
	sess, loop := newTestLoop(t, client, &fakeToolExecutor{tools: map[string]fakeTool{}}, agent.LoopOptions{})

	_, err := loop.RunTurnWithImages(context.Background(), "[Image #1] what is this?", []llm.Image{testPNG}, agent.TurnHooks{})
	if err == nil || !strings.Contains(err.Error(), "main-model") || !strings.Contains(err.Error(), "vision: true") {
		t.Fatalf("err = %v, want a refusal naming the model and the vision setting", err)
	}
	if len(client.reqs) != 0 {
		t.Errorf("%d requests sent, want none", len(client.reqs))
	}
	if h := sess.History(); len(h) != 0 {
		t.Errorf("history = %+v, want the refused prompt left out", h)
	}
}

func TestRunTurnWithImagesSendsThemWithTheUserMessage(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{steps: []scriptedStep{textResp("a cat"), textResp("ok")}}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys"}})
	if err != nil {
		t.Fatal(err)
	}
	router := newFakeModelRouter(client, nil, 100000)
	router.mainSpec.Vision = true
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})

	if _, err := loop.RunTurnWithImages(context.Background(), "[Image #1] what is this?", []llm.Image{testPNG}, agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurnWithImages: %v", err)
	}
	sent := client.reqs[0].Messages
	if got := sent[len(sent)-1]; len(got.Images) != 1 || string(got.Images[0].Data) != string(testPNG.Data) {
		t.Fatalf("user message sent = %+v, want the image attached", got)
	}
	if h := sess.History(); len(h[0].Images) != 1 {
		t.Errorf("history user message = %+v, want the image kept for later requests", h[0])
	}

	// Too many images, or bytes that are not the declared image type, are
	// refused before sending.
	for _, imgs := range [][]llm.Image{
		{testPNG, testPNG, testPNG, testPNG, testPNG},
		{{MediaType: "image/png", Data: []byte("not an image")}},
	} {
		if _, err := loop.RunTurnWithImages(context.Background(), "again", imgs, agent.TurnHooks{}); err == nil {
			t.Errorf("%d images accepted, want a refusal", len(imgs))
		}
	}

	// After a switch to a model without vision, history is sent without the
	// images instead of failing every later turn.
	router.mainSpec.Vision = false
	if _, err := loop.RunTurn(context.Background(), "next", agent.TurnHooks{}); err != nil {
		t.Fatalf("RunTurn: %v", err)
	}
	for _, m := range client.reqs[1].Messages {
		if len(m.Images) > 0 {
			t.Errorf("model without vision was sent an image in %+v", m)
		}
	}
}

func TestCompactionTranscriptShowsImagesAsAMarkerNotTheirBytes(t *testing.T) {
	t.Parallel()

	compactClient := &staticReplyClient{reply: "## Goal\n- describe a screenshot"}
	provider := &fakeCompactionProvider{
		client: compactClient,
		spec:   config.ModelSpec{Provider: "default", Model: "compact", ContextWindow: 100000},
	}
	history := []llm.Message{
		{Role: llm.RoleUser, Content: "[Image #1] what is this?", Images: []llm.Image{testPNG}},
		{Role: llm.RoleAssistant, Content: "a screenshot"},
	}
	if _, _, err := agent.NewBudgetTracker().ForceCompact(context.Background(), history, provider); err != nil {
		t.Fatalf("ForceCompact: %v", err)
	}
	transcript := compactClient.reqs[0].Messages[1].Content
	if !strings.Contains(transcript, "[Image #1] what is this?\n[image]\n") {
		t.Errorf("transcript = %q, want an [image] marker after the text", transcript)
	}
	if strings.Contains(transcript, base64.StdEncoding.EncodeToString(testPNG.Data)) || strings.Contains(transcript, "PNG") {
		t.Errorf("transcript carries the image bytes: %q", transcript)
	}
	for _, m := range compactClient.reqs[0].Messages {
		if len(m.Images) > 0 {
			t.Errorf("compaction request carries an image: %+v", m)
		}
	}
}

func TestImagesAgeOutOfHistoryAfterTwoUserTurns(t *testing.T) {
	t.Parallel()

	withUsage := func(s scriptedStep, in int) scriptedStep {
		s.resp.Usage = llm.TokenUsage{InputTokens: in}
		s.resp.HasUsage = true
		return s
	}
	read := simpleTool("read_file", agent.ToolRiskReadOnly, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
		return agent.ToolResult{Content: strings.Repeat("file line\n", 200)}, nil
	})
	client := &scriptedLoopClient{steps: []scriptedStep{
		withUsage(textResp("four screenshots of a login form"), 6700),
		withUsage(toolResp(llm.ToolCall{ID: "r1", Name: "read_file", Arguments: `{}`}), 6800),
		withUsage(textResp("found it"), 7300),
		textResp("done"),
	}}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{"read_file": read}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	router := newFakeModelRouter(client, nil, 10000)
	router.mainSpec.Vision = true
	loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})

	var actions []agent.BudgetAction
	hooks := agent.TurnHooks{OnBudgetAction: func(a agent.BudgetAction) { actions = append(actions, a) }}
	images := []llm.Image{testPNG, testPNG, testPNG, testPNG}
	prompt := "[Image #1] [Image #2] [Image #3] [Image #4] why does login fail?"
	if _, err := loop.RunTurnWithImages(context.Background(), prompt, images, hooks); err != nil {
		t.Fatal(err)
	}
	if _, err := loop.RunTurn(context.Background(), "check the handler", hooks); err != nil {
		t.Fatal(err)
	}
	if got := client.reqs[2].Messages[1]; len(got.Images) != 4 {
		t.Fatalf("second turn sent the first prompt with %d images, want all 4 kept for two user turns", len(got.Images))
	}
	if _, err := loop.RunTurn(context.Background(), "fix it", hooks); err != nil {
		t.Fatal(err)
	}

	sent := client.reqs[3].Messages[1]
	if len(sent.Images) != 0 || sent.Content != prompt+agent.AgedImagesNote {
		t.Fatalf("third turn sent the first prompt as %q with %d images, want it without images and with the note", sent.Content, len(sent.Images))
	}
	for _, m := range sess.History() {
		if len(m.Images) > 0 {
			t.Fatalf("history still holds images in %q", m.Content)
		}
	}
	// The dropped images leave the usage estimate too: without them the
	// context is far below 60%, so the earlier tool result is not pruned.
	if len(actions) != 0 {
		t.Fatalf("budget actions = %+v, want none once the images are gone", actions)
	}
}

func TestImagesCountTowardTheContextThresholds(t *testing.T) {
	t.Parallel()

	hist := []llm.Message{{Role: llm.RoleUser, Content: "[Image #1] [Image #2] [Image #3] [Image #4]", Images: []llm.Image{testPNG, testPNG, testPNG, testPNG}}}
	ratio := agent.NewBudgetTracker().UsageRatio(agent.PrefixSnapshot{}, hist, 10000)
	if ratio < agent.BatchPruneThreshold {
		t.Fatalf("four images in a 10000-token window give a usage ratio of %.2f, want at least %.2f", ratio, agent.BatchPruneThreshold)
	}
}
