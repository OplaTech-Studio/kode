package ui

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
)

const relayAnswer = relayText + relayDrawings

const relayDrawings = "\n```chart\ntype: bar\nTháng một: 10\nTháng hai: 12\nTháng ba: 15\nTháng tư: 14\n```\n\n```mermaid\nflowchart LR\nA[Người dùng] --> B[Biểu mẫu đăng nhập] --> C{Mật khẩu đúng?}\nC -->|đúng| D[Trang chủ]\nC -->|sai| E[Báo lỗi]\n```\n"

const relayText = `Một đoạn văn dài mà cửa sổ hẹp phải bẻ thành nhiều dòng, rồi cửa sổ rộng lại phải nối các dòng đó lại như cũ, không để dòng nào cụt. Đoạn này còn đi tiếp thêm vài dòng nữa để cửa sổ kịp hẹp lại rồi rộng ra trong lúc chữ vẫn đang tới, vì chỉ khi đó mới có những dòng được bẻ cho hai bề rộng khác nhau trong cùng một đoạn.

1. Mục đầu tiên cũng dài hơn một dòng của cửa sổ hẹp, nên phần sau của nó đứng thẳng dưới chữ đầu tiên của mục.

> A quote that is longer than one row of the narrow window keeps its bar in front of every row it takes.

See https://example.com/a/very/long/address/that/no/narrow/window/has/room/for/in/one/row.html for more.

| Cách | Thời gian | Ghi chú của người viết bảng này |
|---|---:|---|
| dùng cache cho mọi lần đọc | 2 s | cần thêm bộ nhớ trên máy chủ và một cách để xóa |
| chia nhỏ | 5 s | dễ hiểu |
`

// relayRig is a Screen with a Renderer that prints an answer in it.
type relayRig struct {
	t   *testing.T
	tty *resizableTTY
	s   *Screen
	r   *Renderer
}

func newRelayRig(t *testing.T, cols, rows int) relayRig {
	t.Helper()
	styles := NewStyles(true)
	tty := newResizableTTY(cols, rows)
	s := NewScreen(io.Discard, tty, styles)
	if err := s.enter(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.exit)
	r := NewRenderer(s, styles)
	r.SetInteractive(func() int { w, _, _ := tty.Size(); return w })
	return relayRig{t: t, tty: tty, s: s, r: r}
}

// print prints all that a conversation holds, the answer in chunks of n bytes. While
// its first paragraph comes, it runs the funcs in at, one after another.
func (g relayRig) print(n int, at ...func()) {
	g.t.Helper()
	g.r.Banner(BannerInfo{Version: "v1.2.3", CWD: "/work/a-project", Art: AxolotlWelcome(g.r.styles), ArtWidth: AxolotlWidth(), Width: g.r.cols()})
	g.r.Info("a notice that is long enough to need more than one row in a window as narrow as the one here")
	out := g.r.BeginStream()
	for i := 0; i < len(relayAnswer); i += n {
		if k := i / 160; k > 0 && k <= len(at) && (i-n)/160 < k { // each 160 bytes are a row or more
			at[k-1]()
		}
		if err := out.WriteText(relayAnswer[i:min(len(relayAnswer), i+n)]); err != nil {
			g.t.Fatal(err)
		}
	}
	if err := out.Finish(); err != nil {
		g.t.Fatal(err)
	}
	g.r.TurnFooter(llm.UsageSummary{InputTokens: 1200, OutputTokens: 80, TotalCostUSD: 0.0001, HasCostUSD: true}, 1500_000_000, 1)
}

// rows are all rows of the conversation.
func (g relayRig) rows() []string {
	g.s.mu.Lock()
	defer g.s.mu.Unlock()
	g.s.syncSizeLocked()
	out := make([]string, len(g.s.vt.lines))
	for i := range out {
		var b strings.Builder
		for _, c := range g.s.vt.appendCells(nil, i) {
			b.WriteString(c.ch)
		}
		out[i] = strings.TrimRight(b.String(), " ")
	}
	return out
}

// However often the window changes, before, after or while something is printed, the
// conversation looks as if it had been printed in the window as it is.
func TestTheConversationIsLaidOutForTheWindowAsItIs(t *testing.T) {
	t.Parallel()
	fresh := map[int]string{}
	for _, cols := range []int{36, 60, 100} {
		g := newRelayRig(t, cols, 40)
		g.print(7)
		fresh[cols] = strings.Join(g.rows(), "\n")
	}
	for _, tc := range []struct{ printed, meanwhile, then int }{
		{100, 100, 60}, {60, 60, 100}, {60, 60, 36}, {36, 36, 100}, {100, 60, 100}, {60, 100, 60}, {36, 100, 60}, {100, 36, 36},
	} {
		t.Run(fmt.Sprint(tc), func(t *testing.T) {
			t.Parallel()
			g := newRelayRig(t, tc.printed, 40)
			to := func(cols int) func() { return func() { g.tty.resize(cols, 40); g.rows() } }
			g.print(7, to(tc.meanwhile))
			to(tc.then)()
			if got := strings.Join(g.rows(), "\n"); got != fresh[tc.then] {
				t.Errorf("printed at %d, then %d, now %d columns:\n%s\nwant\n%s", tc.printed, tc.meanwhile, tc.then, got, fresh[tc.then])
			}
			g = newRelayRig(t, tc.printed, 40)
			g.print(7, to(tc.meanwhile), to(tc.then))
			if got := strings.Join(g.rows(), "\n"); got != fresh[tc.then] {
				t.Errorf("begun at %d, then %d, and over at %d columns:\n%s\nwant\n%s", tc.printed, tc.meanwhile, tc.then, got, fresh[tc.then])
			}
		})
	}
}

// Rows that are measured or drawn elsewhere have none of the marks for the Screen.
func TestACopyOfAStreamThatPrintsElsewhereMarksNothing(t *testing.T) {
	t.Parallel()
	g := newRelayRig(t, 36, 20)
	md := *g.r.BeginStream().md
	var b strings.Builder
	md.out = &b
	if err := md.Write(relayAnswer); err != nil {
		t.Fatal(err)
	}
	if got := b.String(); strings.Contains(got, markOpen) || !strings.Contains(got, "Một đoạn") {
		t.Errorf("it printed %q", got)
	}
}

// The headings of a page stand out from its rows in both views, and nothing else does: not its first
// line, a line that no row belongs to, or what another command has printed.
func TestTheHeadingsOfAPageStandOut(t *testing.T) {
	t.Parallel()
	const page = "since you wrote \"go\", 10m ago\n\nneeds you\n  the goal\n\ndone\n  1 file edited: a.go +1 -0\n\na last word"
	st := NewStyles(false)
	for name, out := range map[string]io.Writer{"classic": &bytes.Buffer{}, "fullscreen": newFullscreenRig(t, 80, 24).scr} {
		r := NewRenderer(out, st)
		r.SetInteractive(func() int { return 80 })
		a := NewActivity(r, false, nil)
		prompt := strings.Count(a.besideRows("/x", page, nil, false), sgrBold)
		for how, rows := range map[string]struct {
			text string
			bold int
		}{"alone": {r.commandResult(page, true), 2}, "beside the work": {a.besideRows("/recap all", page, func(int) string { return page }, false), 2 + prompt}, "of another command": {r.commandResult(page, false), 0}} {
			for _, heading := range []string{"needs you", "done"} {
				if strings.Contains(rows.text, st.Bold(heading)+"\n") != (rows.bold > 0) {
					t.Errorf("%s, %s: %q in\n%q", name, how, heading, rows.text)
				}
			}
			if got := strings.Count(rows.text, sgrBold); got != rows.bold {
				t.Errorf("%s, %s: %d texts stand out, want %d:\n%q", name, how, got, rows.bold, rows.text)
			}
		}
	}
	var printed bytes.Buffer
	NewRenderer(&printed, st).CommandPage(func(int) string { return page })
	if !strings.Contains(printed.String(), st.Bold("done")) {
		t.Errorf("the page of a command: %q", printed.String())
	}
}

// What a command laid out in columns has them for the width that the window has now.
func TestCommandPageIsLaidOutAgainForAnotherWidth(t *testing.T) {
	t.Parallel()

	lay := func(width int) string {
		return "commands:\n" + FormatHelp([]SlashItem{{Name: "doctor", Description: "check the setup: provider, sandbox, tools"}}, HelpKeys, width)
	}
	const cost = "session usage:\n  requests         2\n  input tokens     10,294 (cached 3,600 · 35%)"
	for name, prints := range map[string]func(g *relayRig, a *Activity, resize func()){
		"between two turns": func(g *relayRig, _ *Activity, resize func()) { g.r.CommandPage(lay); resize() },
		"beside a turn":     func(_ *relayRig, a *Activity, resize func()) { a.AnswerNow("/help", "", lay); resize() },
		"rows beside it":    func(_ *relayRig, a *Activity, resize func()) { a.Answer("/cost", cost, nil, false); resize() },
		"behind a reply": func(_ *relayRig, a *Activity, resize func()) {
			a.Streaming()
			a.AnswerNow("/cost", cost, nil)
			resize()
			a.Finish()
		},
	} {
		show := func(cols, then int) string {
			g := newRelayRig(t, cols, 30)
			prints(&g, NewActivity(g.r, false, nil), func() { g.tty.resize(then, 30) })
			return strings.Join(g.rows(), "\n")
		}
		for _, cols := range []int{100, 30} {
			if got, want := show(cols, 50), show(50, 50); got != want {
				t.Errorf("%s, from %d to 50 columns:\n%s\nwant\n%s", name, cols, got, want)
			}
		}
	}
}
