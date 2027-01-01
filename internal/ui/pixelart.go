package ui

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// axolotlJSON is kode's color mascot: pixel rows of one-letter palette keys
// ("." is transparent) plus a "#RRGGBB" palette.
//
//go:embed axolotl.json
var axolotlJSON []byte

const (
	maxSpriteCols = 60
	maxSpriteRows = 40
)

type rgb struct{ r, g, b uint8 }

type pixelPack struct {
	palette map[byte]rgb
	welcome map[string][]string
	mini    map[string][]string
	loaf    map[string][]string // a size larger, for other screens
}

// parsePixelPack decodes and validates a sprite pack. Even the embedded pack is
// checked, since it came from outside the codebase: every pixel must be "." or
// a one-letter palette key and every color "#RRGGBB", so the escape codes kode
// draws with are built only from these numbers and nothing in the file can
// reach the terminal as text.
func parsePixelPack(raw []byte) (pixelPack, error) {
	var doc struct {
		Palette map[string]string `json:"palette"`
		Welcome struct {
			Frames map[string][]string `json:"frames"`
		} `json:"welcome"`
		Mini struct {
			Frames map[string][]string `json:"frames"`
		} `json:"loaf_mini"`
		Micro struct {
			Frames map[string][]string `json:"frames"`
		} `json:"micro"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return pixelPack{}, fmt.Errorf("decode sprite pack: %w", err)
	}
	p := pixelPack{palette: make(map[byte]rgb, len(doc.Palette)), welcome: doc.Welcome.Frames, mini: doc.Mini.Frames, loaf: doc.Mini.Frames}
	// The pet uses the smallest set the pack has.
	if len(doc.Micro.Frames) > 0 {
		p.mini = doc.Micro.Frames
	}
	for key, hex := range doc.Palette {
		if len(key) != 1 || key == "." {
			return pixelPack{}, fmt.Errorf("palette key %q must be one character other than '.'", key)
		}
		c, err := parseHexColor(hex)
		if err != nil {
			return pixelPack{}, err
		}
		p.palette[key[0]] = c
	}
	if _, ok := p.welcome["idle"]; !ok {
		return pixelPack{}, errors.New("sprite pack has no welcome idle frame")
	}
	if err := p.checkFrames(p.welcome); err != nil {
		return pixelPack{}, err
	}
	if err := p.checkFrames(p.loaf); err != nil {
		return pixelPack{}, err
	}
	if len(p.mini) > 0 {
		if _, ok := p.mini["idle"]; !ok {
			return pixelPack{}, errors.New("sprite pack has mini frames but no mini idle frame")
		}
		if err := p.checkFrames(p.mini); err != nil {
			return pixelPack{}, err
		}
	}
	return p, nil
}

// checkFrames requires every frame of a set to be within bounds, rectangular,
// the same size as the others, and drawn only with palette keys or '.'.
func (p pixelPack) checkFrames(frames map[string][]string) error {
	width, height := -1, -1
	for name, rows := range frames {
		if len(rows) == 0 || len(rows) > maxSpriteRows || len(rows[0]) == 0 || len(rows[0]) > maxSpriteCols {
			return fmt.Errorf("frame %q must be 1..%d x 1..%d pixels", name, maxSpriteCols, maxSpriteRows)
		}
		if width >= 0 && (len(rows[0]) != width || len(rows) != height) {
			return fmt.Errorf("frame %q differs in size from the other frames of its set", name)
		}
		width, height = len(rows[0]), len(rows)
		for _, row := range rows {
			if len(row) != width {
				return fmt.Errorf("frame %q has rows of different widths", name)
			}
			for i := 0; i < len(row); i++ {
				if _, ok := p.palette[row[i]]; !ok && row[i] != '.' {
					return fmt.Errorf("frame %q uses %q, which is not in the palette", name, row[i])
				}
			}
		}
	}
	return nil
}

func parseHexColor(s string) (rgb, error) {
	if len(s) != 7 || s[0] != '#' {
		return rgb{}, fmt.Errorf("color %q must be #RRGGBB", s)
	}
	v, err := strconv.ParseUint(s[1:], 16, 32)
	if err != nil {
		return rgb{}, fmt.Errorf("color %q must be #RRGGBB", s)
	}
	return rgb{uint8(v >> 16), uint8(v >> 8), uint8(v)}, nil
}

// trimBlankRows drops fully transparent pixel rows at the bottom of a frame.
func trimBlankRows(rows []string) []string {
	for len(rows) > 0 && strings.Trim(rows[len(rows)-1], ".") == "" {
		rows = rows[:len(rows)-1]
	}
	return rows
}

// renderHalfBlocks draws two pixel rows per terminal row: the upper pixel is
// the foreground of "▀" and the lower one its background, or "▄" alone when
// only the lower pixel is set. Every row is exactly as wide as the frame.
func renderHalfBlocks(rows []string, pal map[byte]rgb) []string {
	var out []string
	for y := 0; y < len(rows); y += 2 {
		top := rows[y]
		bot := strings.Repeat(".", len(top))
		if y+1 < len(rows) {
			bot = rows[y+1]
		}
		var b strings.Builder
		for x := 0; x < len(top); x++ {
			t, hasTop := pal[top[x]]
			u, hasBot := pal[bot[x]]
			switch {
			case !hasTop && !hasBot:
				b.WriteString(sgrReset + " ")
			case !hasBot:
				fmt.Fprintf(&b, "%s\x1b[38;2;%d;%d;%dm▀", sgrReset, t.r, t.g, t.b)
			case !hasTop:
				fmt.Fprintf(&b, "%s\x1b[38;2;%d;%d;%dm▄", sgrReset, u.r, u.g, u.b)
			default:
				fmt.Fprintf(&b, "\x1b[38;2;%d;%d;%d;48;2;%d;%d;%dm▀", t.r, t.g, t.b, u.r, u.g, u.b)
			}
		}
		b.WriteString(sgrReset)
		out = append(out, b.String())
	}
	return out
}

var axolotlPack = sync.OnceValues(func() (pixelPack, error) { return parsePixelPack(axolotlJSON) })

// AxolotlWelcome returns kode's welcome sprite as terminal rows, only its shape when
// colors are off, or nil when the pack is invalid.
func AxolotlWelcome(s Styles) []string {
	p, err := axolotlPack()
	if err != nil {
		return nil
	}
	if s.NoColor() {
		return renderShape(p.welcomeFrame("idle"))
	}
	return p.welcomeRows("idle")
}

// eyeKey is the palette key of the eyes and the mouth.
const eyeKey = 'E'

// renderShape is renderHalfBlocks without colors: the body in the color of the text, the
// eyes and the mouth left open in it.
func renderShape(rows []string) []string {
	drawn := func(y, x int) bool { return y < len(rows) && rows[y][x] != '.' && rows[y][x] != eyeKey }
	var out []string
	for y := 0; y < len(rows); y += 2 {
		var b strings.Builder
		for x := range len(rows[y]) {
			switch top, bot := drawn(y, x), drawn(y+1, x); {
			case top && bot:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bot:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		out = append(out, b.String())
	}
	return out
}

// welcomeRows renders a welcome frame, nil when the pack has none of that name.
func (p pixelPack) welcomeRows(name string) []string {
	return renderHalfBlocks(p.welcomeFrame(name), p.palette)
}

// welcomeFrame is the pixels of a welcome frame. Every frame keeps the height of the
// tallest, so the art never changes size between frames.
func (p pixelPack) welcomeFrame(name string) []string {
	rows, ok := p.welcome[name]
	if !ok {
		return nil
	}
	keep := 0
	for _, f := range p.welcome {
		keep = max(keep, len(trimBlankRows(f)))
	}
	return rows[:keep]
}

// introSteps is the banner axolotl's greeting: a frame of the welcome set and
// when it starts. The last step is the idle frame the banner keeps.
var introSteps = []struct {
	at    time.Duration
	frame string
}{
	{0, "happy"},
	{250 * time.Millisecond, "idle"},
	{400 * time.Millisecond, "happy"},
	{650 * time.Millisecond, "idle"},
	{800 * time.Millisecond, "blink"},
	{time.Second, "idle"},
}

// axolotlIntro returns the greeting's steps, the frames the pack lacks left
// out, or nil when no step would change the idle frame.
func axolotlIntro() []introStep {
	p, err := axolotlPack()
	if err != nil {
		return nil
	}
	var steps []introStep
	moves := false
	for _, st := range introSteps {
		if rows := p.welcomeRows(st.frame); rows != nil {
			steps = append(steps, introStep{at: st.at, rows: rows, idle: st.frame == "idle"})
			moves = moves || st.frame != "idle"
		}
	}
	if !moves {
		return nil
	}
	return steps
}

// AxolotlWidth is the width in terminal columns of the welcome sprite.
func AxolotlWidth() int {
	p, err := axolotlPack()
	if err != nil {
		return 0
	}
	return len(p.welcome["idle"][0])
}

// inputBoxRows is the height of the input box under the pet: two rules, the
// prompt line and the status line.
const inputBoxRows = 4

// petMinCols is the narrowest terminal that still shows the pet: below it the
// prompt needs every column.
const petMinCols = 60

// petMinRows is the shortest terminal that still shows it: below it the
// conversation needs every row.
const petMinRows = 15

// Pet timing. The blink and typing pace follow the design's reference GIF.
const (
	petBlinkEvery   = 4 * time.Second
	petBlinkFor     = 180 * time.Millisecond
	petTypingStep   = 250 * time.Millisecond
	petTypingLinger = 600 * time.Millisecond
	petFlashFor     = 3 * time.Second
	petSleepAfter   = 5 * time.Minute
)

// Pet is the small animated axolotl drawn at the right edge just above the
// prompt. Its frame follows what is happening, in this order: a state set by
// the agent loop (SetState), a short flash after an answer or an error, typing
// while the user types, sleeping after a long idle, a brief blink, else idle.
// It stays hidden while a row of the welcome banner's mascot may be on screen,
// so the big and the small axolotl never show at the same time.
type Pet struct {
	mu     sync.Mutex
	frames map[string][]string
	width  int
	now    func() time.Time

	start        time.Time
	agentState   string
	flash        string
	flashUntil   time.Time
	typingSince  time.Time
	lastKey      time.Time
	lastActivity time.Time

	// screen, when set, is the output that knows whether the banner's
	// mascot is in view; without one the pet always shows.
	screen *Screen
}

// NewAxolotlPet returns the pet, or nil when colors are off or the pack is invalid.
func NewAxolotlPet(s Styles) *Pet {
	if s.NoColor() {
		return nil
	}
	p, err := axolotlPack()
	if err != nil || len(p.mini) == 0 {
		return nil
	}
	// Drop the empty pixel rows that every frame shares at the bottom, so all
	// states keep one height and the prompt never jumps between them.
	keep := 0
	for _, rows := range p.mini {
		keep = max(keep, len(trimBlankRows(rows)))
	}
	frames := make(map[string][]string, len(p.mini))
	for name, rows := range p.mini {
		frames[name] = renderHalfBlocks(rows[:keep], p.palette)
	}
	pet := &Pet{frames: frames, width: len(p.mini["idle"][0])}
	pet.setClock(time.Now)
	return pet
}

func (p *Pet) setClock(now func() time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.now = now
	p.start = now()
	p.lastActivity = p.start
}

// Width is the pet's width in terminal columns.
func (p *Pet) Width() int { return p.width }

// SetState shows a state chosen by the agent loop until it is cleared with "".
// A name with frames <name>_a and <name>_b alternates them ("typing" while a
// tool runs, "thinking" while the model works); other names must be frames of
// the pet, and unknown ones clear the state.
func (p *Pet) SetState(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.frames[name]; !ok && p.frames[name+"_a"] == nil {
		name = ""
	}
	p.agentState = name
	p.lastActivity = p.now()
}

// Flash shows a state for a while: "happy" for a few seconds, "error" until
// the next keystroke, so a glance at the pet still tells that the last turn
// failed.
func (p *Pet) Flash(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if _, ok := p.frames[name]; !ok {
		return
	}
	until := p.now().Add(petFlashFor)
	if name == "error" {
		until = p.now().Add(petSleepAfter)
	}
	p.flash, p.flashUntil = name, until
	p.lastActivity = p.now()
}

// keyPressed records a keystroke: the pet types along and wakes up.
func (p *Pet) keyPressed() {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	if now.Sub(p.lastKey) > petTypingLinger {
		p.typingSince = now
	}
	p.lastKey, p.lastActivity = now, now
	if p.flash == "error" {
		p.flash = ""
	}
}

// Rows returns the current frame as terminal rows, each exactly Width wide.
func (p *Pet) Rows() []string {
	return p.frames[p.frameName()]
}

func (p *Pet) frameName() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	alternate := func(name string, since time.Time) string {
		if (now.Sub(since)/petTypingStep)%2 == 0 {
			return name + "_a"
		}
		return name + "_b"
	}
	typingFrame := func(since time.Time) string { return alternate("typing", since) }
	switch {
	case p.agentState != "" && p.frames[p.agentState+"_a"] != nil:
		return alternate(p.agentState, p.start)
	case p.agentState != "":
		return p.agentState
	case p.flash != "" && now.Before(p.flashUntil):
		return p.flash
	case now.Sub(p.lastKey) <= petTypingLinger:
		return typingFrame(p.typingSince)
	case now.Sub(p.lastActivity) >= petSleepAfter:
		return "sleeping"
	case now.Sub(p.start)%petBlinkEvery >= petBlinkEvery-petBlinkFor && p.frames["blink"] != nil:
		// The blink closes each period, so a pet that just appeared has open eyes.
		return "blink"
	}
	return "idle"
}

// shownFrame is the frame to draw, "" in a short terminal and while a row of the
// welcome banner's mascot may be on screen.
func (p *Pet) shownFrame() string {
	p.mu.Lock()
	screen := p.screen
	p.mu.Unlock()
	if screen.isShort() || screen.bannerInView() {
		return ""
	}
	return p.frameName()
}

// isShort reports whether the terminal is too short for the pet.
func (s *Screen) isShort() bool {
	if s == nil {
		return false
	}
	_, rows, err := s.tty.Size()
	return err == nil && rows > 0 && rows < petMinRows
}

// visibleRows returns the frame to draw above the prompt or beside the
// spinner, or nil while the banner's mascot may be on screen.
func (p *Pet) visibleRows() []string {
	return p.frames[p.shownFrame()]
}

// petRowsLocked is the pet over the input box, nil while it does not show: kode's
// axolotl is on the board already, and works beside the spinner during a turn.
func (s *editSession) petRowsLocked(cols int) []string {
	pet := s.editor.pet
	if pet == nil || s.done || s.transient || s.background || cols < petMinCols || s.editor.agents.view == boardView {
		return nil
	}
	return pet.visibleRows()
}

func (p *Pet) setScreen(s *Screen) {
	p.mu.Lock()
	p.screen = s
	p.mu.Unlock()
}
