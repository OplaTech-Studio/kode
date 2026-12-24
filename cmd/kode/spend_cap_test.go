package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

func TestMaxBudgetStopsTheTurn(t *testing.T) {
	t.Parallel()

	requests := 0
	srv := newFakeSSEServer(t, func(int, int) []string { // never finishes by itself
		requests++
		return []string{
			`data: {"choices":[{"delta":{"content":"looking","tool_calls":[{"index":0,"id":"c1","type":"function","function":{"name":"list_dir","arguments":"{\"path\":\".\"}"}}]}}]}`,
			`data: {"choices":[],"usage":{"prompt_tokens":1000,"completion_tokens":100}}`,
			`data: [DONE]`,
		}
	})
	opts, err := parseFlags([]string{"--output-format", "json", "--max-budget-usd", "0.007", "-p", "go"})
	if err != nil {
		t.Fatal(err)
	}
	_, opts.CWD = newTUITestRepo(t, srv.URL, "")
	opts.HomeDir = t.TempDir()
	writePricedProviderConfig(t, opts.HomeDir, srv.URL) // $0.003 a request
	var stdout bytes.Buffer
	err = runApp(context.Background(), opts, strings.NewReader(""), &stdout, io.Discard)
	if !errors.Is(err, llm.ErrSpendCap) || requests != 3 {
		t.Errorf("%d requests, then %v; want 3 and the spend cap", requests, err)
	}
	events, _ := decodeNDJSONLines(t, stdout.String())
	if last := events[len(events)-1]; last.Subtype != "error_max_budget_usd" || !last.IsError || last.CostUSD < 0.007 {
		t.Errorf("result %+v", last)
	}
}

func TestMaxBudgetNeedsAPrice(t *testing.T) {
	t.Parallel()

	run := runPrint(t, "", strings.NewReader(""), answerDone, "--max-budget-usd", "1", "-p", "go")
	if !errors.Is(run.err, llm.ErrSpendCap) || !strings.Contains(run.err.Error(), "test-main") || len(run.requests) > 0 {
		t.Errorf("%d requests, error %v; want none and the model without a price", len(run.requests), run.err)
	}
	for _, amount := range []string{"0", "-1", "NaN", "Inf", "ten"} {
		if _, err := parseFlags([]string{"--max-budget-usd", amount, "-p", "go"}); err == nil {
			t.Errorf("--max-budget-usd %s was accepted", amount)
		}
	}
}
