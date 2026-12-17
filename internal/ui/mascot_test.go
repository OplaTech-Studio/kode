package ui_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rivo/uniseg"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestValidateMascot(t *testing.T) {
	t.Parallel()

	cat := " /\\_/\\\n( o.o )\n > ^ <"
	for name, tc := range map[string]struct {
		in      string
		want    string
		wantErr bool
	}{
		"plain art":                 {in: cat, want: cat},
		"code fence and blank rows": {in: "```\n\n" + cat + "   \n\n```\n", want: cat},
		"empty":                     {in: " \n\n", wantErr: true},
		"too many lines":            {in: strings.Repeat("x\n", 9), wantErr: true},
		"too wide":                  {in: strings.Repeat("x", 25), wantErr: true},
		"wide runes count double":   {in: strings.Repeat("猫", 13), wantErr: true},
		"escape sequence":           {in: "cat\x1b]52;c;ZXZpbA==\x07", wantErr: true},
		"bidi override":             {in: "cat \u202e", wantErr: true},
		"tab":                       {in: "c\tat", wantErr: true},
	} {
		got, err := ui.ValidateMascot(tc.in)
		if (err != nil) != tc.wantErr || (!tc.wantErr && got != tc.want) {
			t.Errorf("%s: ValidateMascot = %q, %v; want %q, error %v", name, got, err, tc.want, tc.wantErr)
		}
	}
	if _, err := ui.ValidateMascot(ui.DefaultMascot); err != nil {
		t.Errorf("DefaultMascot is invalid: %v", err)
	}
}

func TestBannerBoxesATextMascotLikeTheSprite(t *testing.T) {
	t.Parallel()

	info := ui.BannerInfo{
		Version: "v0.1.0", MainModel: "gpt-4.1", CWD: "/Users/me/GolandProjects/kode", HomeDir: "/Users/me",
		Mascot: ui.DefaultMascot,
	}
	want := map[int]string{
		80: `╭─────────────────────────────────────────────────────────────────────────────╮
│                                                                             │
│   .----.    kode v0.1.0                                                     │
│  ( o  o )                                                                   │
│  |  >_  |   model: gpt-4.1                                                  │
│   '----'    cwd: ~/GolandProjects/kode                                      │
│                                                                             │
│             /help for commands · ? for shortcuts                            │
│                                                                             │
╰─────────────────────────────────────────────────────────────────────────────╯
`,
		60: `╭──────────────────────────────────────────────────╮
│                                                  │
│   .----.    kode v0.1.0                          │
│  ( o  o )                                        │
│  |  >_  |   model: gpt-4.1                       │
│   '----'    cwd: ~/GolandProjects/kode           │
│                                                  │
│             /help for commands · ? for shortcuts │
│                                                  │
╰──────────────────────────────────────────────────╯
`,
	}
	for cols, w := range want {
		var out bytes.Buffer
		info.Width = cols
		ui.NewRenderer(&out, ui.NewStyles(true)).Banner(info)
		if out.String() != w {
			t.Errorf("NO_COLOR banner at %d columns =\n%s\nwant\n%s", cols, out.String(), w)
		}
	}

	// With colors off the box is as wide as around the color sprite.
	for _, cwd := range []string{info.CWD, "/Users/me/GolandProjects/clients/acme/some/deeply/nested/project"} {
		color := info
		color.CWD, color.Width, color.Mascot = cwd, 80, ""
		color.Art, color.ArtWidth = ui.AxolotlWelcome(ui.NewStyles(false)), ui.AxolotlWidth()
		plain := info
		plain.CWD, plain.Width = cwd, 80
		var c, p bytes.Buffer
		ui.NewRenderer(&c, ui.NewStyles(false)).Banner(color)
		ui.NewRenderer(&p, ui.NewStyles(true)).Banner(plain)
		cw := uniseg.StringWidth(stripANSI(strings.SplitN(c.String(), "\n", 2)[0]))
		if pw := uniseg.StringWidth(strings.SplitN(p.String(), "\n", 2)[0]); pw != cw {
			t.Errorf("cwd %s: NO_COLOR box %d columns, color box %d", cwd, pw, cw)
		}
	}

	// A long cwd is shortened from the left and never reaches the last column.
	info.CWD = "/Users/me/GolandProjects/clients/acme/some/deeply/nested/project-with-a-long-name"
	for _, cols := range []int{40, 60, 80} {
		var out bytes.Buffer
		info.Width = cols
		ui.NewRenderer(&out, ui.NewStyles(true)).Banner(info)
		if !strings.Contains(out.String(), "project-with-a-long-name") {
			t.Errorf("cwd tail missing at %d columns:\n%s", cols, out.String())
		}
		for _, line := range strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n") {
			if w := uniseg.StringWidth(line); w > cols-1 {
				t.Errorf("banner line %d columns wide at %d columns: %q", w, cols, line)
			}
		}
	}

	var out bytes.Buffer
	ui.NewRenderer(&out, ui.NewStyles(true)).Banner(ui.BannerInfo{Version: "v0.1.0", MainModel: "gpt-4.1", CWD: "/repo"})
	if out.String() != "kode v0.1.0 · model: gpt-4.1 · cwd: /repo\n" {
		t.Errorf("Banner without mascot = %q, want the one-line header", out.String())
	}
}
