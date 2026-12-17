package ui_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OplaTech-Studio/kode/internal/ui"
)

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

	t.Run("double Esc outside window re-arms instead of rewinding", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		cur := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		nowFn := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return cur
		}
		advance := func(d time.Duration) {
			mu.Lock()
			cur = cur.Add(d)
			mu.Unlock()
		}

		pr, pw := io.Pipe()
		t.Cleanup(func() { _ = pw.Close() })
		var out bytes.Buffer
		ed := ui.NewEditor(ui.EditorOptions{
			In:       pr,
			Out:      &out,
			Styles:   ui.NewStyles(true),
			Terminal: newFakeTTY(80, 24),
			Now:      nowFn,
		})

		done := make(chan error, 1)
		go func() {
			_, err := ed.ReadLine(context.Background(), "> ")
			done <- err
		}()

		_, _ = io.WriteString(pw, "\x1b")
		time.Sleep(80 * time.Millisecond) // let escTimeout (50ms) settle
		advance(2 * time.Second)          // past doubleEscRewindWindow

		_, _ = io.WriteString(pw, "\x1b")
		time.Sleep(80 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("expired second Esc triggered ReadLine return: %v", err)
		default:
		}

		// Third Esc arrives within window of the second Esc -> triggers rewind.
		advance(100 * time.Millisecond)
		_, _ = io.WriteString(pw, "\x1b")
		select {
		case err := <-done:
			if !errors.Is(err, ui.ErrRewindRequested) {
				t.Fatalf("ReadLine err = %v, want ErrRewindRequested", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for third Esc to trigger rewind")
		}
	})

	t.Run("Esc closes menus help and bash mode without falsely triggering rewind", func(t *testing.T) {
		t.Parallel()
		// 1) "?" opens shortcut list -> first Esc closes it -> second Esc only arms -> typing "ok\r" submits "ok".
		edHelp := ui.NewEditor(ui.EditorOptions{
			In:       strings.NewReader("?\x1b\x1bok\r"),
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
			In:       strings.NewReader("!\x1b\x1bhi\r"),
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
			In:       strings.NewReader("/\x1b\x1bhelp\r"),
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
				step{question: "Rewind to before a turn", keys: "\x1b[B\r"},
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

	t.Run("typeahead keys before rewind dialog appears are discarded", func(t *testing.T) {
		t.Parallel()
		tty := newFakeTTY(80, 24)
		tty.unread.Store(2)
		p, ed, kb, scr := newScriptedPrompter(tty, step{"Restore workspace files to before this turn?", "n"})
		ctx := testContext(t)

		// Trailing "y\r" arrives right after ReadLine in the same read chunk before ConfirmRewind opens;
		// typeahead discard must drop "y\r" AND flush tty.unread so "y" does not confirm the rewind.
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
			t.Fatalf("expected pre-buffered 'y' discarded by typeahead protection, got confirmed=%v err=%v", confirmed, err)
		}
		if tty.unread.Load() != 0 || !strings.Contains(scr.String(), "ignored") {
			t.Fatalf("expected typeahead flush and ignored-keys notice, unread=%d out=%q", tty.unread.Load(), scr.String())
		}
	})
}
