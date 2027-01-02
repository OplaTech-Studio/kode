package ui

import (
	"bytes"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rivo/uniseg"
)

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestEmbeddedAxolotlRendersAsHalfBlocks(t *testing.T) {
	t.Parallel()

	lines := AxolotlWelcome(NewStyles(false))
	if len(lines) != 8 {
		t.Fatalf("welcome renders %d terminal rows, want 8", len(lines))
	}
	for i, line := range lines {
		visible := sgr.ReplaceAllString(line, "")
		if strings.Trim(visible, " ▀▄") != "" {
			t.Errorf("row %d has text besides half blocks and spaces: %q", i, visible)
		}
		if w := uniseg.StringWidth(visible); w != 32 {
			t.Errorf("row %d is %d columns wide, want 32", i, w)
		}
	}
	shape := AxolotlWelcome(NewStyles(true))
	for i, row := range shape {
		if uniseg.StringWidth(row) != 32 || strings.Contains(row, "\x1b") {
			t.Errorf("NO_COLOR: row %d = %q, want 32 columns without colors", i, row)
		}
	}
	if len(shape) != 8 || !strings.Contains(shape[3], "█▀") {
		t.Errorf("NO_COLOR: %q, want the same animal with open eyes", shape)
	}
}

// The mascot looks straight ahead: only the light in its eyes is on one side, sleeping floats its
// marks on the right, and typing alternates left and right paws as mirror images.
func TestTheMascotIsEven(t *testing.T) {
	t.Parallel()
	pack, err := axolotlPack()
	if err != nil {
		t.Fatal(err)
	}
	eye := strings.NewReplacer("W", "E")
	sleep := strings.NewReplacer("W", "E", "Y", ".")
	for name, rows := range pack.welcome {
		if name == "typing_a" || name == "typing_b" {
			continue
		}
		plain := eye
		if name == "sleeping" {
			plain = sleep
		}
		for y, row := range rows {
			other := []byte(row)
			slices.Reverse(other)
			if plain.Replace(row) != plain.Replace(string(other)) {
				t.Errorf("%s: row %d is not the same on both sides: %s", name, y, row)
			}
		}
	}
	a, b := pack.welcome["typing_a"], pack.welcome["typing_b"]
	if len(a) == 0 || len(a) != len(b) {
		t.Fatalf("typing pair missing or mismatched: %d vs %d", len(a), len(b))
	}
	for y := range a {
		other := []byte(a[y])
		slices.Reverse(other)
		if eye.Replace(string(other)) != eye.Replace(b[y]) {
			t.Errorf("typing_a/typing_b row %d are not mirror images: %s vs %s", y, a[y], b[y])
		}
	}
}

func TestParsePixelPackRejectsUnsafeData(t *testing.T) {
	t.Parallel()

	frame := func(rows ...string) string {
		return `{"palette":{"P":"#FFA7BE"},"welcome":{"frames":{"idle":["` + strings.Join(rows, `","`) + `"]}}}`
	}
	for name, raw := range map[string]string{
		"palette not #RRGGBB":    `{"palette":{"P":"red"},"welcome":{"frames":{"idle":["PP","PP"]}}}`,
		"palette key too long":   `{"palette":{"PP":"#FFFFFF"},"welcome":{"frames":{"idle":["PP","PP"]}}}`,
		"pixel not in palette":   frame("PX", "PP"),
		"escape byte in a frame": frame("P\u001b", "PP"),
		"ragged rows":            frame("PPP", "PP"),
		"too wide":               frame(strings.Repeat("P", 61), strings.Repeat("P", 61)),
		"no idle frame":          `{"palette":{"P":"#FFFFFF"},"welcome":{"frames":{"happy":["PP","PP"]}}}`,
	} {
		if _, err := parsePixelPack([]byte(raw)); err == nil {
			t.Errorf("%s: parsePixelPack accepted it", name)
		}
	}
}

func TestBannerDrawsAWelcomeBoxAroundTheSpriteAndSessionInfo(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	art := []string{"\x1b[38;2;1;2;3m▀▀\x1b[0m", "\x1b[38;2;1;2;3m▄ \x1b[0m"}
	NewRenderer(&out, NewStyles(false)).Banner(BannerInfo{
		Version: "v0.1.0", Model: "some-model · high", CWD: "/r" + strings.Repeat("x", 200),
		Art: art, ArtWidth: 2, Width: 80,
	})
	if !strings.Contains(out.String(), "\x1b[38;2;1;2;3m") {
		t.Error("sprite colors were escaped instead of drawn")
	}
	lines := strings.Split(strings.TrimRight(sgr.ReplaceAllString(out.String(), ""), "\n"), "\n")
	if !strings.HasPrefix(lines[0], "╭") || !strings.HasPrefix(lines[len(lines)-1], "╰") {
		t.Fatalf("banner is not a rounded box:\n%s", strings.Join(lines, "\n"))
	}
	width := uniseg.StringWidth(lines[0])
	if width > 79 {
		t.Errorf("box is %d columns wide in an 80-column terminal", width)
	}
	text := strings.Join(lines, "\n")
	for _, want := range []string{"kode v0.1.0", "some-model · high", "cwd: …", "/help for commands"} {
		if !strings.Contains(text, want) {
			t.Errorf("banner lacks %q:\n%s", want, text)
		}
	}
	for i, line := range lines {
		if w := uniseg.StringWidth(line); w != width {
			t.Errorf("row %d is %d columns, want %d (box edges must line up):\n%s", i, w, width, text)
		}
		if i > 0 && i < len(lines)-1 && (!strings.HasPrefix(line, "│") || !strings.HasSuffix(line, "│")) {
			t.Errorf("row %d lacks side borders: %q", i, line)
		}
	}
}

func TestBannerDropsTheSpriteInANarrowTerminal(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer
	NewRenderer(&out, NewStyles(false)).Banner(BannerInfo{
		Version: "v0.1.0", CWD: "/r",
		Art: AxolotlWelcome(NewStyles(false)), ArtWidth: AxolotlWidth(), Width: 50,
	})
	text := sgr.ReplaceAllString(out.String(), "")
	if strings.Contains(text, "▀") || !strings.Contains(text, "kode v0.1.0") {
		t.Errorf("50-column banner should keep the text box without the sprite:\n%s", text)
	}
	for _, line := range strings.Split(strings.TrimRight(text, "\n"), "\n") {
		if w := uniseg.StringWidth(line); w > 49 {
			t.Errorf("line is %d columns in a 50-column terminal: %q", w, line)
		}
	}
}

func TestAxolotlPetFramesShareOneSize(t *testing.T) {
	t.Parallel()

	pet := NewAxolotlPet(NewStyles(false))
	if pet == nil {
		t.Fatal("NewAxolotlPet returned nil with colors on")
	}
	// The corner pet is the micro sprite: 10 x 6 px, so 10 columns by 3 rows.
	if pet.Width() != 10 {
		t.Errorf("Width = %d, want 10 columns", pet.Width())
	}
	want := 3
	for _, state := range []string{"idle", "blink", "happy", "error", "sleeping", "typing_a", "typing_b", "thinking_a", "thinking_b", "typing", "thinking"} {
		pet.SetState(state)
		if got := len(pet.Rows()); got != want {
			t.Errorf("state %q renders %d rows, want %d (all frames the same height so the prompt never jumps)", state, got, want)
		}
	}
	pet.SetState("no-such-state")
	if got := sgr.ReplaceAllString(strings.Join(pet.Rows(), "\n"), ""); got == "" {
		t.Error("unknown state should fall back to idle")
	}
	if NewAxolotlPet(NewStyles(true)) != nil {
		t.Error("NO_COLOR must not get a pet")
	}
}

// fakeClock lets tests step the pet's time.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time      { return c.t }
func (c *fakeClock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClockedPet(t *testing.T) (*Pet, *fakeClock) {
	t.Helper()
	pet := NewAxolotlPet(NewStyles(false))
	clock := &fakeClock{t: time.Date(2026, 12, 14, 23, 0, 1, 0, time.UTC)}
	pet.setClock(clock.now)
	return pet, clock
}

// resting reports the idle look, which includes its periodic blink.
func resting(frame string) bool { return frame == "idle" || frame == "blink" }

func TestPetStatesFollowWhatIsHappening(t *testing.T) {
	t.Parallel()

	pet, clock := newClockedPet(t)
	if got := pet.frameName(); got != "idle" {
		t.Fatalf("start = %q, want idle", got)
	}

	// The user types: typing_a and typing_b alternate, then it settles.
	pet.keyPressed()
	first := pet.frameName()
	clock.add(petTypingStep)
	pet.keyPressed()
	second := pet.frameName()
	if first == second || (first != "typing_a" && first != "typing_b") || (second != "typing_a" && second != "typing_b") {
		t.Errorf("typing frames = %q then %q, want typing_a/typing_b alternating", first, second)
	}
	clock.add(petTypingLinger + time.Millisecond)
	if got := pet.frameName(); !resting(got) {
		t.Errorf("after typing stops = %q, want idle", got)
	}

	// A finished answer makes it happy for a while; an error turns the gills coral.
	pet.Flash("happy")
	if got := pet.frameName(); got != "happy" {
		t.Errorf("after an answer = %q, want happy", got)
	}
	clock.add(petFlashFor + time.Millisecond)
	if got := pet.frameName(); !resting(got) {
		t.Errorf("after the flash = %q, want idle", got)
	}
	pet.Flash("error")
	if got := pet.frameName(); got != "error" {
		t.Errorf("after an error = %q, want error", got)
	}
	// The error pose outlasts the happy flash, so a glance later still shows
	// that the last turn failed; the next keystroke clears it.
	clock.add(petFlashFor + time.Second)
	if got := pet.frameName(); got != "error" {
		t.Errorf("%v after an error = %q, want error still", petFlashFor+time.Second, got)
	}
	pet.keyPressed()
	clock.add(petTypingLinger + time.Millisecond)
	if got := pet.frameName(); !resting(got) {
		t.Errorf("after a key following an error = %q, want idle", got)
	}
	pet.Flash("error")

	// Left alone for a long time it falls asleep; any key wakes it.
	clock.add(petSleepAfter + time.Second)
	if got := pet.frameName(); got != "sleeping" {
		t.Errorf("after %v idle = %q, want sleeping", petSleepAfter, got)
	}
	pet.keyPressed()
	clock.add(petTypingLinger + time.Millisecond)
	if got := pet.frameName(); !resting(got) {
		t.Errorf("after waking = %q, want idle", got)
	}

	// A state set by the agent loop wins until it is cleared.
	pet.SetState("typing")
	a := pet.frameName()
	clock.add(petTypingStep)
	if b := pet.frameName(); a == b {
		t.Errorf("agent typing state does not animate: %q then %q", a, b)
	}
	pet.SetState("")
	if got := pet.frameName(); !resting(got) {
		t.Errorf("after clearing the agent state = %q, want idle", got)
	}
}

func TestPetBlinksBrieflyEveryFewSeconds(t *testing.T) {
	t.Parallel()

	pet, clock := newClockedPet(t)
	blinks := 0
	for range int(petBlinkEvery/(50*time.Millisecond)) * 3 {
		if pet.frameName() == "blink" {
			blinks++
		}
		clock.add(50 * time.Millisecond)
	}
	// Three blink periods, each blink shorter than 200ms (under 4 samples).
	if blinks == 0 || blinks > 12 {
		t.Errorf("saw %d blink samples over three periods, want a short blink in each", blinks)
	}
}

func TestRendererDrivesHappyAndErrorFlashes(t *testing.T) {
	t.Parallel()

	pet, _ := newClockedPet(t)
	r := NewRenderer(&bytes.Buffer{}, NewStyles(false))
	r.AttachPet(pet)

	s := r.BeginStream()
	_ = s.WriteText("done")
	_ = s.Finish()
	if got := pet.frameName(); got != "happy" {
		t.Errorf("after a streamed answer = %q, want happy", got)
	}
	r.Error("boom")
	if got := pet.frameName(); got != "error" {
		t.Errorf("after an error = %q, want error", got)
	}
}
