package mcp_test

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/mcp"
)

// pngPixel is a picture that is whole.
const pngPixel = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// What a server sends in an unusual way reaches the model, and what cannot be shown does
// not take the rest of the result with it.
func TestOddResultsKeepWhatTheyHold(t *testing.T) {
	t.Parallel()
	svg := base64.StdEncoding.EncodeToString([]byte("<svg/>"))
	const words = `{"type":"text","text":"The page says 42"}`
	for name, tc := range map[string]struct {
		result string
		want   []string
		never  string
		images int
	}{
		"a picture of a kind that models do not take": {`{"content":[` + words + `,{"type":"image","mimeType":"image/svg+xml","data":"` + svg + `"}]}`,
			[]string{"The page says 42", "[image left out: ", "image/svg+xml"}, "", 0},
		"a picture under another name": {`{"content":[` + words + `,{"type":"image","mimeType":"image/jpg","data":"` + pngPixel + `"}]}`,
			[]string{"The page says 42", "image/png"}, "left out", 1},
		"a picture without a kind": {`{"content":[{"type":"image","data":"` + pngPixel + `"}]}`, []string{"image/png"}, "left out", 1},
		"structured content alone": {`{"content":[],"structuredContent":{"city":"Hue","temperature":22.5}}`,
			[]string{`{"city":"Hue","temperature":22.5}`}, "empty result", 0},
		"structured content beside its text": {`{"content":[{"type":"text","text":"{\"city\": \"Hue\"}"}],"structuredContent":{"city":"Hue"}}`,
			[]string{`{"city": "Hue"}`}, `{"city":"Hue"}`, 0},
		"nothing at all": {`{"content":null,"structuredContent":null}`, []string{"(empty result)"}, "", 0},
		"the word null":  {`{"content":[{"type":"text","text":"null"}]}`, []string{"\nnull\n"}, "empty result", 0},
		"an empty file": {`{"content":[{"type":"resource","resource":{"uri":"file:///a.txt","mimeType":"text/plain","text":""}}]}`,
			[]string{"[resource file:///a.txt]", "(empty)"}, "binary", 0},
		"a binary file": {`{"content":[{"type":"resource","resource":{"uri":"file:///a.zip","mimeType":"application/zip","blob":"UEsDBA=="}}]}`,
			[]string{"file:///a.zip", "application/zip", "binary"}, "UEsDBA", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			env := newRedTeamEnv(t, "default")
			configureLookup(t, env, "srv")
			mgr := newManager(t, env, mcp.ManagerOptions{StdioStarter: lookupServer(replyTo("tools/call", func(id json.RawMessage) string { return rpcResult(id, tc.result) }))})
			if err := mgr.DiscoverStartup(t.Context()); err != nil {
				t.Fatal(err)
			}
			out := lookupResult(t, mgr)
			for _, want := range tc.want {
				if !strings.Contains(out.Content, want) {
					t.Errorf("no %q in %s", want, out.Content)
				}
			}
			if tc.never != "" && strings.Contains(out.Content, tc.never) {
				t.Errorf("%q in %s", tc.never, out.Content)
			}
			if out.IsError || len(out.Images) != tc.images {
				t.Errorf("error %t with %d pictures, want none with %d", out.IsError, len(out.Images), tc.images)
			}
		})
	}
}
