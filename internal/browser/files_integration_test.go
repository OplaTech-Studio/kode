//go:build integration

package browser_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A page of the workspace opens by its path, with what it loads, and reads no secret.
func TestIntegrationBrowserOpensAFileOfTheWorkspace(t *testing.T) {
	ib := newIntegrationBrowser(t)
	for name, text := range map[string]string{
		"site/index.html": `<!doctype html><title>Shop</title><link rel="stylesheet" href="style.css"><h1>Tea</h1><p id="out">waiting</p>
<script src="/site/app.js"></script>`,
		"site/style.css": "h1{color:rgb(1, 2, 3)}",
		"site/app.js": `(async () => {
  const env = await fetch("/.env"), data = await (await fetch("../data.json")).json();
  document.getElementById("out").textContent = "price " + data.price + ", secret " + env.status + ", " + getComputedStyle(document.querySelector("h1")).color;
})()`,
		"data.json": `{"price": 42}`,
		".env":      "KEY=1",
	} {
		p := filepath.Join(ib.worktree, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out, err := ib.reg.Execute(context.Background(), "browser_open", json.RawMessage(`{"url":"site/index.html"}`))
	if err != nil || out.IsError || !strings.Contains(out.Content, "Shop") {
		t.Fatalf("browser_open = %+v, %v", out, err)
	}
	want := "price 42, secret 403, rgb(1, 2, 3)"
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		out, err = ib.reg.Execute(context.Background(), "browser_snapshot", json.RawMessage(`{}`))
		if err != nil || out.IsError {
			t.Fatalf("browser_snapshot = %+v, %v", out, err)
		}
		if strings.Contains(out.Content, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the page does not say %q:\n%s", want, out.Content)
		}
	}
}
