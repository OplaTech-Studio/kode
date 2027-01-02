package ui_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

func TestASecondEscCountsForAsLongAsTheHintStands(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		defer func() { _ = pw.Close() }()
		ed := ui.NewEditor(ui.EditorOptions{In: pr, Out: io.Discard, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24), Now: time.Now})
		var got error
		done := false
		go func() {
			_, got = ed.ReadLine(t.Context(), "> ")
			done = true
		}()
		press := func(key string) {
			_, _ = io.WriteString(pw, key)
			time.Sleep(80 * time.Millisecond) // the editor waits 50 ms for the rest of a sequence
			synctest.Wait()
		}
		// Another key takes the hint away, and what it does with it. With text in the
		// box two of them clear that.
		for _, key := range []string{"\x1b", "x", "\x1b", "\x1b", "\x1b"} {
			press(key)
		}
		if done {
			t.Fatalf("an Esc without the hint ended ReadLine: %v", got)
		}
		time.Sleep(time.Minute) // the hint has gone by itself, so that one Esc is the first again
		press("\x1b")
		if done {
			t.Fatalf("one Esc long after the hint ended ReadLine: %v", got)
		}
		time.Sleep(5 * time.Second)
		press("\x1b")
		if !done || !errors.Is(got, ui.ErrRewindRequested) {
			t.Fatalf("Esc under the hint: ended %v, err = %v; want ErrRewindRequested", done, got)
		}
	})
}

func TestDoubleEscClearsTheTextAndCtrlYPutsItBack(t *testing.T) {
	t.Parallel()
	for keys, want := range map[string]string{
		"draft\x1b\x1b\x1b[99~\x19\r": "draft",
		"draft\x1b\x1b\x1b[99~new\r":  "new",
		"draft\x1b\x1b[99~s\r":        "drafts",
	} {
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{In: strings.NewReader(keys), Out: &out, Styles: ui.NewStyles(true), Terminal: newFakeTTY(80, 24)})
		if line, err := ed.ReadLine(context.Background(), "> "); err != nil || line != want {
			t.Errorf("%q gives %q, %v; want %q", keys, line, err, want)
		}
		if !strings.Contains(out.String(), "press esc again to clear the text") {
			t.Errorf("%q: nothing says what Esc does:\n%s", keys, out.String())
		}
	}
}

func TestEditorDoubleEscRequestsRewindWithoutBreakingSingleEsc(t *testing.T) {
	t.Parallel()

	t.Run("double Esc on empty buffer returns ErrRewindRequested", func(t *testing.T) {
		t.Parallel()
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("\x1b\x1b"),
			Out:      &out,
			Styles:   ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24),
		})
		line, err := ed.ReadLine(context.Background(), "> ")
		if !errors.Is(err, ui.ErrRewindRequested) || line != "" {
			t.Fatalf("ReadLine = %q, %v; want \"\", ErrRewindRequested", line, err)
		}
	})

	t.Run("Esc closes menus help and bash mode without falsely triggering rewind", func(t *testing.T) {
		t.Parallel()
		// 1) "?" opens shortcut list -> first Esc closes it -> second Esc only arms -> typing "ok\r" submits "ok".
		edHelp := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("?\x1b\x1b\x1b[99~ok\r"),
			Out:      &bytes.Buffer{},
			Styles:   ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24),
		})
		line, err := edHelp.ReadLine(context.Background(), "> ")
		if err != nil || line != "ok" {
			t.Fatalf("after ? + Esc + Esc + ok: line=%q err=%v, want \"ok\", nil", line, err)
		}

		// 2) "!" enters bash mode -> first Esc leaves bash mode -> second Esc only arms -> typing "hi\r" submits "hi".
		edBash := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("!\x1b\x1b\x1b[99~hi\r"),
			Out:      &bytes.Buffer{},
			Styles:   ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24),
		})
		line, err = edBash.ReadLine(context.Background(), "> ")
		if err != nil || line != "hi" || edBash.TakeBash() {
			t.Fatalf("after ! + Esc + Esc + hi: line=%q err=%v, want normal prompt \"hi\"", line, err)
		}

		// 3) "/" opens slash menu -> Esc closes menu, second Esc on non-empty "/" buffer does not rewind -> "help\r" submits "/help".
		edMenu := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("/\x1b\x1b\x1b[99~help\r"),
			Out:      &bytes.Buffer{},
			Styles:   ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24),
			Commands: func() []ui.SlashItem {
				return []ui.SlashItem{{Name: "help", Description: "show commands"}}
			},
		})
		line, err = edMenu.ReadLine(context.Background(), "> ")
		if err != nil || line != "/help" {
			t.Fatalf("after / + Esc + Esc + help: line=%q err=%v, want \"/help\"", line, err)
		}
	})

	t.Run("HelpKeys lists esc esc shortcut", func(t *testing.T) {
		t.Parallel()
		found := slices.ContainsFunc(ui.HelpKeys, func(k ui.HelpKey) bool {
			return k.Keys == "esc esc" && strings.Contains(k.Does, "/rewind")
		})
		if !found {
			t.Fatalf("HelpKeys missing esc esc row: %+v", ui.HelpKeys)
		}
	})
}

func TestPrompterRewindPickerAndDialogs(t *testing.T) {
	t.Parallel()

	for _, noColor := range []bool{false, true} {
		label := "color"
		if noColor {
			label = "no_color"
		}
		t.Run(label, func(t *testing.T) {
			t.Parallel()
			kb := newKeyboard()
			scr := newScreen(kb,
				step{question: "Go back to before which message?", keys: "\x1b[B\r"},
				step{question: "What do you want to rewind?", keys: "1"},
				step{question: "Do you want to proceed with this rewind?", keys: "y"},
			)
			styles := ui.NewStyles(noColor)
			ed := ui.NewEditor(ui.EditorOptions{
				In:       kb,
				Out:      scr,
				Styles:   styles,
				Terminal: newFakeTTY(90, 30),
			})
			p := ui.NewPrompter(ui.PrompterOptions{
				Editor: ed,
				Out:    scr,
				Styles: styles,
			})

			ctx := testContext(t)
			turns := []ui.RewindTurnSummary{
				{Turn: 2, Prompt: "second prompt \x1b]52;c;evil\x07", ChangedFiles: 2},
				{Turn: 1, Prompt: "first prompt", ChangedFiles: 1},
			}
			chosen, ok, err := p.PickRewindTurn(ctx, turns)
			if err != nil || !ok || chosen != 1 {
				t.Fatalf("PickRewindTurn = %d, %v, %v; want 1, true, nil", chosen, ok, err)
			}

			mode, err := p.PickRewindMode(ctx, turns[1], 2, 2)
			if err != nil || mode != ui.RewindBoth {
				t.Fatalf("PickRewindMode = %v, %v; want RewindBoth", mode, err)
			}

			confirmed, err := p.ConfirmRewind(ctx, ui.RewindConfirmPrompt{
				Turn:         1,
				Prompt:       "first prompt",
				Mode:         ui.RewindBoth,
				TurnsRemoved: 2,
				Files: []ui.RewindFileSummary{
					{Path: "pkg/a.go", Action: "restore", Added: 3, Removed: 5, Restorable: true},
					{Path: "pkg/new.go", Action: "delete", Removed: 10, Restorable: true},
					{Path: "pkg/shell.go", Restorable: false, Reason: "modified outside kode's file tools"},
				},
			})
			if err != nil || !confirmed {
				t.Fatalf("ConfirmRewind = %v, %v; want true, nil", confirmed, err)
			}

			rendered := scr.String()
			if strings.Contains(rendered, "\x1b]52;") {
				t.Fatalf("OSC 52 sequence escaped TermSafe in rewind UI: %q", rendered)
			}
			for _, want := range []string{
				"shell commands",
				"2 files changed",
				"since then: 2 turns, 2 files changed",
				"pkg/a.go",
				"+3",
				"-5",
				"delete",
				"pkg/new.go",
				"not restorable",
				"pkg/shell.go",
			} {
				if !strings.Contains(rendered, want) {
					t.Errorf("rendered rewind UI missing %q:\n%s", want, rendered)
				}
			}
		})
	}

	t.Run("keys typed before the rewind dialog appears do not confirm it", func(t *testing.T) {
		t.Parallel()
		tty := newFakeTTY(80, 24)
		p, ed, kb, scr := newScriptedPrompter(tty, step{"Restore workspace files to before this turn?", "n"})
		ctx := testContext(t)

		// The "y\r" at the end arrives in one chunk with the line, before ConfirmRewind opens.
		kb.keys <- []byte("prompt\ry\r")
		if line, err := ed.ReadLine(ctx, "> "); err != nil || line != "prompt" {
			t.Fatalf("ReadLine = %q, %v", line, err)
		}
		confirmed, err := p.ConfirmRewind(ctx, ui.RewindConfirmPrompt{
			Turn:         1,
			Prompt:       "first prompt",
			Mode:         ui.RewindCodeOnly,
			TurnsRemoved: 1,
			Files:        []ui.RewindFileSummary{{Path: "a.go", Action: "restore", Added: 1, Restorable: true}},
		})
		if err != nil || confirmed {
			t.Fatalf("the y typed before the dialog confirmed it: %v, %v", confirmed, err)
		}
		if !strings.Contains(scr.String(), "those 2 keys came before you could read this") {
			t.Fatalf("the dialog does not say that it ignored them: %q", scr.String())
		}
	})
}
