package agent_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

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

	// Too many images, bytes that are not the declared image type, or only a
	// part of an image are refused before sending.
	cutOff, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAQAAAAECAAAAACMmsGiAAAAD0lEQVR4nGNITEpOYUAlAD2QBikaUg==")
	if err != nil {
		t.Fatal(err)
	}
	for _, imgs := range [][]llm.Image{
		{testPNG, testPNG, testPNG, testPNG, testPNG},
		{{MediaType: "image/png", Data: []byte("not an image")}},
		{{MediaType: "image/png", Data: cutOff}},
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
	if _, _, err := agent.NewBudgetTracker().ForceCompact(context.Background(), history, agent.Compaction{Provider: provider}); err != nil {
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

const shotMarker = "[Image #1] [untrusted image returned by tool]"

// newShotLoop is a loop on a vision model with a tool that returns one
// screenshot ("shot") and one that returns text only ("note").
func newShotLoop(t *testing.T, client llm.Client, window int, initial []llm.Message) *agent.Loop {
	t.Helper()
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"shot": simpleTool("shot", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "shot", Images: []llm.Image{testPNG}}, nil
		}),
		"note": simpleTool("note", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "noted"}, nil
		}),
	}}
	sess, err := agent.NewSession(agent.SessionOptions{
		Prefix:         agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()},
		InitialHistory: initial,
	})
	if err != nil {
		t.Fatal(err)
	}
	router := newFakeModelRouter(client, nil, window)
	router.mainSpec.Vision = true
	return agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
}

func shotStep(tool, id string, input int) scriptedStep {
	s := toolResp(llm.ToolCall{ID: id, Name: tool, Arguments: `{}`})
	if input > 0 {
		s.resp.Usage, s.resp.HasUsage = llm.TokenUsage{InputTokens: input}, true
	}
	return s
}

// Large pictures go sooner than small ones.
func TestLargeScreenshotsMakeRoom(t *testing.T) {
	t.Parallel()

	large := llm.Image{MediaType: "image/png", Data: append(slices.Clone(testPNG.Data), make([]byte, 400<<10)...)}
	exec := &fakeToolExecutor{tools: map[string]fakeTool{
		"shot": simpleTool("shot", agent.ToolRiskExecShell, func(context.Context, json.RawMessage) (agent.ToolResult, error) {
			return agent.ToolResult{Content: "shot", Images: []llm.Image{large}}, nil
		}),
	}}
	sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()}})
	if err != nil {
		t.Fatal(err)
	}
	client := &scriptedLoopClient{}
	for i := range 5 {
		client.steps = append(client.steps, shotStep("shot", fmt.Sprint("s", i), 0))
	}
	client.steps = append(client.steps, textResp("seen"))
	router := newFakeModelRouter(client, nil, 200000)
	router.mainSpec.Vision = true
	if _, err := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec}).RunTurn(context.Background(), "look", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	for shots, keep := range []int{0, 1, 2, 3, 2, 3} {
		checkNewestShots(t, client.reqs[shots], keep)
	}
}

// While all pictures fit none goes, however old: the prompt cache would be lost from
// there on.
func TestPicturesStayWhileAllOfThemFit(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{}
	var answers []scriptedStep
	for range 6 {
		answers = append(answers, textResp("seen"))
	}
	client.steps = answers
	loop := newShotLoop(t, client, 200000, nil)
	for i := range 6 {
		if _, err := loop.RunTurnWithImages(t.Context(), fmt.Sprintf("[Image #1] page %d", i), []llm.Image{testPNG}, agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
	}
	last := client.reqs[5].Messages
	for i, m := range client.reqs[4].Messages {
		if fmt.Sprint(m) != fmt.Sprint(last[i]) {
			t.Errorf("message %d is not the same one turn later: %.80q, %.80q", i, m.Content, last[i].Content)
		}
	}
	if got := last[len(last)-11]; len(got.Images) != 1 {
		t.Errorf("the first message has %d pictures: %.80q", len(got.Images), got.Content)
	}
}

// checkNewestShots requires the newest keep screenshots of req to carry their
// image and every older one to say its image is gone.
func checkNewestShots(t *testing.T, req llm.ChatRequest, keep int) {
	t.Helper()
	var shots []llm.Message
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser && strings.HasPrefix(m.Content, shotMarker) {
			shots = append(shots, m)
		}
	}
	for i, m := range shots {
		want := i >= len(shots)-keep
		if got := len(m.Images) == 1; got != want || strings.HasSuffix(m.Content, agent.AgedImagesNote) == want {
			t.Errorf("screenshot %d of %d: %d images, content %q; want image %v", i+1, len(shots), len(m.Images), m.Content, want)
		}
	}
}

// A picture the user attached stays for its whole turn and the next one,
// however many screenshots tools return; those stay up to a tenth of the window.
func TestPromptImageOutlivesToolScreenshots(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{steps: []scriptedStep{
		shotStep("shot", "s1", 0), shotStep("shot", "s2", 0), shotStep("shot", "s3", 0), shotStep("shot", "s4", 0),
		textResp("matched"), textResp("second turn"), textResp("third turn"),
	}}
	loop := newShotLoop(t, client, 32000, nil)
	const prompt = "[Image #1] make the page match this mockup"
	if _, err := loop.RunTurnWithImages(context.Background(), prompt, []llm.Image{testPNG}, agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	for _, next := range []string{"check the spacing", "ship it"} {
		if _, err := loop.RunTurn(context.Background(), next, agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
	}

	for i, req := range client.reqs[:6] {
		if got := req.Messages[1]; len(got.Images) != 1 || got.Content != prompt {
			t.Errorf("request %d sends the prompt as %q with %d images", i, got.Content, len(got.Images))
		}
		checkNewestShots(t, req, 2)
	}
	third := client.reqs[6]
	if got := third.Messages[1]; len(got.Images) != 0 || got.Content != prompt+agent.AgedImagesNote {
		t.Errorf("third turn sends the first prompt as %q with %d images", got.Content, len(got.Images))
	}
	checkNewestShots(t, third, 0)
}

// An agent that compares screenshots opens again what is taken from it. In a real
// run one picture was opened 19 times while only the two newest stayed.
func TestScreenshotsStayUntilTheyAreManyAndGoTogether(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{}
	for i := range 14 {
		client.steps = append(client.steps, shotStep("shot", fmt.Sprint("s", i), 0))
	}
	client.steps = append(client.steps, textResp("matched"))
	loop := newShotLoop(t, client, 200000, nil)
	if _, err := loop.RunTurn(context.Background(), "compare the pages", agent.TurnHooks{}); err != nil {
		t.Fatal(err)
	}
	for shots, req := range client.reqs {
		keep := shots
		if shots > 12 {
			keep = shots - 7 // seven went together
		}
		checkNewestShots(t, req, keep)
	}
}

func TestTextSentMidTurnDoesNotPushAScreenshotOut(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{steps: []scriptedStep{
		shotStep("shot", "s1", 0), shotStep("note", "n1", 0), shotStep("shot", "s2", 0), textResp("done"), textResp("all of it"),
	}}
	loop := newShotLoop(t, client, 32000, nil)
	step := 0
	hooks := agent.TurnHooks{TakeUserMessages: func() []string {
		if step++; step == 2 {
			return []string{"keep going"}
		}
		return nil
	}}
	if _, err := loop.RunTurn(context.Background(), "compare the pages", hooks); err != nil {
		t.Fatal(err)
	}
	checkNewestShots(t, client.reqs[3], 2)
}

// A screenshot dropped mid-turn no longer counts toward the context, so it
// cannot trigger pruning.
func TestScreenshotDroppedMidTurnLeavesTheUsageEstimate(t *testing.T) {
	t.Parallel()

	client := &scriptedLoopClient{steps: []scriptedStep{
		shotStep("shot", "s1", 1000), shotStep("shot", "s2", 3000), shotStep("shot", "s3", 5000), textResp("done"),
	}}
	loop := newShotLoop(t, client, 10000, []llm.Message{
		{Role: llm.RoleUser, Content: "old turn"},
		toolCallMsg("o1"), toolResultMsg("o1"),
		{Role: llm.RoleAssistant, Content: "done"},
	})
	var actions []agent.BudgetAction
	hooks := agent.TurnHooks{OnBudgetAction: func(a agent.BudgetAction) { actions = append(actions, a) }}
	if _, err := loop.RunTurn(context.Background(), "take three screenshots", hooks); err != nil {
		t.Fatal(err)
	}
	if len(actions) != 0 {
		t.Fatalf("budget actions = %+v, want none: with the dropped image forgotten the context stays under 60%%", actions)
	}
}

// Files are read in parallel: their images arrive in call order, up to the
// limit of one message, and a failed read brings none.
func TestImagesOfParallelReadsArriveInOrder(t *testing.T) {
	t.Parallel()

	image := func(name string) llm.Image {
		return llm.Image{MediaType: "image/png", Data: append(slices.Clone(testPNG.Data), name...)}
	}
	var calls []llm.ToolCall
	for i := range 6 {
		calls = append(calls, llm.ToolCall{ID: fmt.Sprintf("c%d", i), Name: "read", Arguments: fmt.Sprintf(`{"i":%d}`, i)})
	}
	for _, vision := range []bool{true, false} {
		exec := &fakeToolExecutor{tools: map[string]fakeTool{
			"read": simpleTool("read", agent.ToolRiskReadOnly, func(_ context.Context, raw json.RawMessage) (agent.ToolResult, error) {
				var a struct{ I int }
				if err := json.Unmarshal(raw, &a); err != nil {
					return agent.ToolResult{}, err
				}
				time.Sleep(time.Duration(6-a.I) * time.Millisecond) // the last call is the first to finish
				return agent.ToolResult{Content: "seen", Images: []llm.Image{image(fmt.Sprint(a.I))}, IsError: a.I == 0}, nil
			}),
		}}
		sess, err := agent.NewSession(agent.SessionOptions{Prefix: agent.PrefixOptions{BaseSystemPrompt: "Sys", Tools: exec.Specs()}})
		if err != nil {
			t.Fatal(err)
		}
		client := &scriptedLoopClient{steps: []scriptedStep{toolResp(calls...), textResp("done")}}
		router := newFakeModelRouter(client, nil, 100000)
		router.mainSpec.Vision = vision
		loop := agent.NewLoop(agent.LoopOptions{Session: sess, Router: router, Executor: exec})
		if _, err := loop.RunTurn(context.Background(), "look", agent.TurnHooks{}); err != nil {
			t.Fatal(err)
		}
		msgs := client.reqs[1].Messages
		last := msgs[len(msgs)-1]
		for _, m := range msgs[:len(msgs)-1] {
			if len(m.Images) > 0 {
				t.Errorf("vision %v: a %s message carries images", vision, m.Role)
			}
		}
		if !vision {
			if last.Role != llm.RoleUser || len(last.Images) != 0 || !strings.Contains(last.Content, "does not accept images") {
				t.Errorf("a model without vision is told %q with %d images", last.Content, len(last.Images))
			}
			continue
		}
		want := []llm.Image{image("1"), image("2"), image("3"), image("4")}
		if !reflect.DeepEqual(last.Images, want) || !strings.HasPrefix(last.Content, "[Image #1] [Image #2] [Image #3] [Image #4] [untrusted") {
			t.Errorf("the images are %q with the text %q", last.Images, last.Content)
		}
		if over := msgs[len(msgs)-2]; !strings.Contains(over.Content, "1 of its images left out") {
			t.Errorf("the read over the limit says %q", over.Content)
		}
	}
}
