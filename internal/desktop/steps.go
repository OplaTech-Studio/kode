package desktop

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/textutil"
)

// The steps that an agent can name.
const (
	doPress  = "press"
	doFill   = "fill"
	doMenu   = "menu"
	doExpect = "expect"
)

const (
	maxSteps = 20
	// maxFilled bounds all that a list of steps writes: a person reads it before.
	maxFilled = 4 << 10
	// maxOld is how much of what a field holds is shown beside what comes in its place.
	maxOld = 80
	// maxBrief is how much of a name stands in the line for who looks on.
	maxBrief = 30
	// maxShownName is the longest name that a question shows. What is longer is not pressed:
	// nobody would read to its end.
	maxShownName = 500

	// A window is taken for settled when two readings of it are the same.
	settleEvery = 120 * time.Millisecond
	settleMost  = 1500 * time.Millisecond
	// expectMost is how long what a step brings may take to show.
	expectMost = 5 * time.Second
)

// step is one thing to do in an app.
type step struct {
	Do     string `json:"do"`
	Name   string `json:"name,omitempty"`
	Number int    `json:"number,omitempty"` // of a thing in the last view, in place of its name
	Text   string `json:"text,omitempty"`

	// What the step was found to mean when it was asked about: the thing, which it is of
	// several that look the same, what stands beside it, and the titles on the way in the
	// menus. All of it is in the question, and has to be so still when the step is done.
	is     *Element
	which  string
	beside []Element
	chosen string
	menus  []string
}

// menuPath is the way to an item, such as File > Export.
func (s step) menuPath() []string {
	parts := strings.Split(s.Name, ">")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func (s step) check(can Ability) error {
	named := s.Name != "" || s.Number > 0
	switch s.Do {
	case doPress:
		if !named {
			return errors.New("press needs the name or the number of a thing")
		}
	case doFill:
		if !named {
			return errors.New("fill needs the name or the number of a field")
		}
	case doMenu:
		if can&CanUseMenus == 0 {
			return errors.New("menus cannot be used here")
		}
		if path := s.menuPath(); len(path) < 2 || slices.Contains(path, "") {
			return fmt.Errorf("menu needs the whole way, such as \"File > Save\", not %q", s.Name)
		}
	case doExpect:
		if strings.TrimSpace(s.Text) == "" {
			return errors.New("expect needs the text that should show")
		}
	default:
		return fmt.Errorf("%q is no step: there are press, fill, menu and expect", s.Do)
	}
	return nil
}

// checkSteps reports the first step that cannot be meant.
func checkSteps(steps []step, can Ability) error {
	if len(steps) == 0 {
		return errors.New("no steps were given")
	}
	if len(steps) > maxSteps {
		return fmt.Errorf("%d steps are too many for one call; %d are the most", len(steps), maxSteps)
	}
	size := 0
	for i, s := range steps {
		if err := s.check(can); err != nil {
			return fmt.Errorf("step %d: %w", i+1, err)
		}
		size += len(s.Text)
	}
	if size > maxFilled {
		return fmt.Errorf("the steps write %d bytes, and %d are the most in one call", size, maxFilled)
	}
	return nil
}

// String is the step as a person reads it, with all that it writes and all that says what it
// does.
func (s step) String() string {
	switch {
	case s.Do == doExpect:
		return fmt.Sprintf("see whether %q shows", s.Text)
	case s.Do == doMenu:
		way := s.menus
		if way == nil {
			way = s.menuPath()
		}
		return fmt.Sprintf("choose in the menus %q", whole(strings.Join(way, " > "))) + s.chosen
	case s.is == nil:
		return fmt.Sprintf("%s %q", s.Do, s.Name)
	}
	what := fmt.Sprintf("%s %q", s.is.Role, whole(s.is.Name))
	switch {
	case s.is.Name == "":
		what = s.is.Role.String() + " without a name"
	case s.is.Lent:
		what = fmt.Sprintf("%s after the text %q", s.is.Role, whole(s.is.Name))
	}
	if s.is.In != "" {
		what += fmt.Sprintf(" in %q", whole(s.is.In))
	}
	what += s.which
	if s.Do == doFill {
		what = fmt.Sprintf("fill %s with %q", what, s.Text)
		if s.is.Value != "" {
			what += fmt.Sprintf(" in place of %q (%d characters)", clip(s.is.Value, maxOld), len([]rune(s.is.Value)))
		}
		return what + s.context()
	}
	verb := "press "
	switch s.is.Role {
	case CheckBox:
		verb = cmp.Or(map[string]string{isOff: "turn on ", isOn: "turn off "}[s.is.Value], "switch over ")
	case Choice, Row:
		verb = "choose "
	case Link:
		if what += ", which does not say where it leads"; s.is.To != "" {
			what = strings.TrimSuffix(what, "does not say where it leads") + "leads to " + whole(s.is.To)
		}
	}
	return verb + what + s.context()
}

// context says what stands beside the thing of a step.
func (s step) context() string {
	switch {
	case len(s.beside) > 0:
		return fmt.Sprintf(", beside %q", said(s.beside)) + s.chosen
	case s.is.Role == Button || s.is.Role == Link:
		return cmp.Or(s.chosen, ", with nothing beside it that says more")
	}
	return ""
}

// brief names steps in one line, for who looks on.
func brief(steps []step) string {
	var b []string
	for _, s := range steps {
		switch {
		case s.Do == doExpect:
		case s.is != nil:
			b = append(b, strings.TrimSpace(s.Do+" "+clip(s.is.Name, maxBrief)))
		default:
			b = append(b, clip(strings.Join(s.menus, " > "), maxBrief))
		}
	}
	return clip(strings.Join(b, ", "), maxOld*2)
}

// grave reports whether a person wants to be asked about s even where they let kode work
// without asking: it looks like deleting, sending or paying, it says yes to something, it
// throws a longer text away, or kode cannot tell which of several things it is about. This
// goes by words and is a help, not a wall: the yes to the app is what allows a step.
func (s step) grave() bool {
	switch {
	case s.Do == doExpect:
		return false
	case s.Do == doMenu:
		return hasWord(strings.Join(s.menus, " > "), graveWords)
	case strings.Contains(s.which, cannotTell):
		return true
	case s.Do == doFill:
		return len([]rune(s.is.Value)) > maxOld && !strings.Contains(s.Text, s.is.Value)
	case s.is.Role != Button && s.is.Role != Link && s.is.Role != MenuItem:
		return false
	}
	// A bin or a cross says as little as no name, and a secret may have hidden the word. In a
	// dialog the question says what "Got it" does.
	return !strings.ContainsFunc(s.is.Name, unicode.IsLetter) || strings.Contains(s.is.Name, hidden) || hasWord(s.is.Name, graveWords) ||
		slices.ContainsFunc(s.beside, func(t Element) bool {
			return t.Role == Text && strings.Contains(t.Name, "?") && hasWord(t.Name, graveWords)
		})
}

// whole is a text without what nobody sees, not cut.
func whole(s string) string { return textutil.OneLine(s, 0) }

func (s step) fits(r Role) bool {
	if s.Do == doFill {
		return r.fillable() || r == Secret // refused by name, and not as unknown
	}
	return r.pressable()
}

// worker does steps in one window of an app.
type worker struct {
	sys  System
	app  App
	seen view // what the agent saw last: its numbers count there
	// asked is the window as the question was made from it. A step changes in it only what it
	// wrote or switched itself: whatever else has changed, the next step may mean another thing.
	asked view
	// written are the fields and boxes that the steps of this call fill and switch, filled the
	// places in asked of the fields that are filled already.
	written []Element
	filled  []int
}

// agree finds what every step means in the window as it is now, before anybody is asked.
// What is not there yet nobody could judge, such as the OK of a dialog that a step before it
// opens: it has to be seen first.
func (w *worker) agree(ctx context.Context, steps []step) error {
	now, err := look(ctx, w.sys, w.app, w.seen.window)
	if err != nil {
		return err
	}
	for i := range steps {
		if err := w.mean(ctx, &steps[i], now); err != nil {
			hint := ""
			if i > 0 {
				hint = "\nNothing was done. If an earlier step brings it, give the steps up to that one alone, and the rest once you have seen what came"
			}
			return fmt.Errorf("step %d: %w%s", i+1, err, hint)
		}
	}
	w.seen.window, w.asked = now.window, now
	return nil
}

// mean fills in what s means in v.
func (w *worker) mean(ctx context.Context, s *step, v view) error {
	switch s.Do {
	case doExpect:
		return nil
	case doMenu:
		if err := w.inFront(ctx); err != nil {
			return err
		}
		_, titles, err := w.sys.Menu(ctx, w.app, s.menuPath())
		s.menus, s.chosen = titles, v.chosen()
		return err
	}
	e, err := w.meant(*s, v)
	switch {
	case err != nil:
		return err
	case e.Role == Secret:
		return fmt.Errorf("%q is a field for a secret, which kode never fills: ask the user to do it", clip(e.Name, maxName))
	case len([]rune(e.Name)) > maxShownName || len([]rune(e.In)) > maxShownName || len(e.To) > maxShownName:
		return errors.New("its name or address is too long to be shown to the user, so it is left alone: " + clip(e.Name, maxName))
	}
	s.is, s.beside = &e, v.beside(e, w.sys, w.written)
	if len([]rune(said(s.beside))) > maxSaid {
		return fmt.Errorf("too much text stands beside %q to be shown to the user, so it is left alone", clip(e.Name, maxName))
	}
	if e.Role == Button || e.Role == Link {
		s.chosen = v.chosen()
	} else {
		w.written = append(w.written, e)
	}
	s.which, err = v.which(e, w.sys)
	return err
}

// inFront is an error unless the window that is worked in is the one that the menus act on.
func (w *worker) inFront(ctx context.Context) error {
	windows, err := w.sys.Windows(ctx, w.app)
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(windows, func(o Window) bool { return o.Menus && w.sys.Same(o.Handle, w.seen.window.Handle) }) {
		return fmt.Errorf("the menus act on the front window of the app, and that is not for certain %q. Look at the front one; with a small panel open beside it, no menu is used", clip(w.seen.window.Title, maxName))
	}
	return nil
}

// meant returns what a step names in v.
func (w *worker) meant(s step, v view) (Element, error) {
	if s.Number == 0 {
		return v.find(s.Name, s.fits)
	}
	if s.Number > len(w.seen.things) {
		return Element{}, errNotOne{fmt.Sprintf("there is no number %d in what you saw last", s.Number)}
	}
	old := w.seen.things[s.Number-1]
	i := slices.IndexFunc(v.things, func(e Element) bool { return w.sys.Same(e.Handle, old.Handle) })
	switch {
	case i < 0 || !same(v.things[i], old):
		return Element{}, errNotOne{fmt.Sprintf("number %d is not what you saw any more; look again", s.Number)}
	case s.Name != "" && !sameName(s.Name, old.Name):
		return Element{}, errNotOne{fmt.Sprintf("number %d is not %q but %s", s.Number, s.Name, line(s.Number, old))}
	case !s.fits(old.Role):
		return Element{}, errNotOne{"this cannot be worked with so: " + line(s.Number, old)}
	}
	return v.things[i], nil
}

// same compares what was agreed to with what is there, letter for letter: what it is, its
// name, its place, and where it leads.
func same(a, b Element) bool {
	return a.Role == b.Role && a.Name == b.Name && a.In == b.In && a.To == b.To
}

// do does one step.
func (w *worker) do(ctx context.Context, s step) error {
	if err := w.sys.Ready(ctx); err != nil { // the screen may have been locked since
		return err
	}
	switch s.Do {
	case doExpect:
		return w.expect(ctx, s.Text)
	case doMenu:
		if _, err := w.unchanged(ctx); err != nil {
			return err
		}
		if err := w.inFront(ctx); err != nil {
			return err
		}
		e, titles, err := w.sys.Menu(ctx, w.app, s.menus)
		switch {
		case err != nil:
			return err
		case !slices.Equal(titles, s.menus):
			return errors.New("the menus have changed since")
		case !e.Enabled:
			return errors.New("this item of the menu is off now")
		}
		return w.sys.Press(ctx, e)
	}
	e, err := w.target(ctx, s)
	if err != nil {
		return err
	}
	if s.Do == doPress {
		return w.sys.Press(ctx, e)
	}
	at := w.at(s)
	w.asked.things[at].Value, err = w.fill(ctx, e, s.Text)
	w.filled = append(w.filled, at)
	return err
}

// unchanged reads the window again. It is an error when anything in it is not as it was when
// the question was made, but for what the steps since then wrote and switched themselves.
func (w *worker) unchanged(ctx context.Context) (view, error) {
	v, err := look(ctx, w.sys, w.app, w.asked.window)
	if err != nil {
		return v, err
	}
	if len(v.things) == len(w.asked.things) {
		for _, i := range w.filled {
			if has := v.things[i]; same(has, w.asked.things[i]) && has.Value != w.asked.things[i].Value {
				return v, fmt.Errorf("%q holds %q now, which is not what was written there. Look again, and ask anew", clip(has.Name, maxName), clip(has.Value, maxValue))
			}
		}
	}
	if v.window.Title != w.asked.window.Title || !slices.EqualFunc(v.things, w.asked.things, func(a, b Element) bool { return same(a, b) && a.Value == b.Value }) {
		return v, errors.New("the window has changed since this was asked, by itself or through an earlier step, so this step may mean something else now. Look again, and ask anew")
	}
	return v, nil
}

// at is the place in the window of the thing of a step.
func (w *worker) at(s step) int {
	return slices.IndexFunc(w.asked.things, func(o Element) bool { return w.sys.Same(o.Handle, s.is.Handle) })
}

// switches reports whether s turns something on or off.
func (s step) switches() bool {
	return s.Do == doPress && (s.is.Role == CheckBox || s.is.Role == Choice)
}

// switched takes over what a press did to the thing itself, when that is what the question
// said, and the one other choice that goes off for it. An app can take a box back at once.
func (w *worker) switched(ctx context.Context, s step) error {
	want, at := isOn, w.at(s)
	switch {
	case s.is.Role == Row:
		want = rowChosen
	case s.is.Role == CheckBox && s.is.Value == isOn:
		want = isOff
	}
	// What is gone or drawn anew is left as it is: the next step then says that the window
	// has changed.
	if now, err := w.sys.Now(ctx, *s.is); err == nil {
		if now.Value == want {
			w.asked.things[at].Value = want
		} else if s.switches() && (s.is.Value == isOn || s.is.Value == isOff) {
			return fmt.Errorf("it was pressed, and the app did not keep that: it is %q", now.Value)
		}
	}
	if s.is.Role != Choice {
		return nil
	}
	var off []int
	if v, err := look(ctx, w.sys, w.app, w.asked.window); err == nil && len(v.things) == len(w.asked.things) {
		for i, o := range w.asked.things {
			if i != at && o.Role == Choice && o.In == s.is.In && o.Value == isOn && v.things[i].Value == isOff {
				off = append(off, i)
			}
		}
	}
	if len(off) == 1 { // with more of them, a choice of something else has moved as well
		w.asked.things[off[0]].Value = isOff
	}
	return nil
}

// target returns the thing of a step when all that the question said of it is so still. In a
// window that has not changed it is the one in the same place, even when it was drawn anew.
// At the very last the thing and what the question said beside it are read once more.
func (w *worker) target(ctx context.Context, s step) (Element, error) {
	v, err := w.unchanged(ctx)
	if err != nil {
		return Element{}, err
	}
	e := v.things[w.at(s)]
	switch {
	case !e.Enabled:
		return Element{}, errors.New("it is off now")
	case e.Value != s.is.Value:
		return Element{}, fmt.Errorf("an earlier step changed what it holds: %q", clip(e.Value, maxValue))
	}
	last := v.beside(e, w.sys, nil)
	for _, i := range w.filled {
		last = append(last, v.things[i])
	}
	for _, o := range append(last, e) {
		now, err := w.sys.Now(ctx, o)
		if err != nil {
			return Element{}, err
		}
		if now = labelled([]Element{now})[0]; o.Role == Secret || strings.HasSuffix(o.Name, hidden) {
			continue
		}
		if now.Value != o.Value || now.Name != o.Name && !o.Lent {
			return Element{}, errors.New("it is changing right now; look again")
		}
	}
	return e, nil
}

// fill writes and reads back: an app may say that it took a text and keep the old one.
func (w *worker) fill(ctx context.Context, e Element, text string) (held string, err error) {
	if err := w.sys.Fill(ctx, e, text); err != nil {
		return "", err
	}
	now, err := w.sys.Now(ctx, e)
	if err != nil {
		return "", err
	}
	if strings.ReplaceAll(now.Value, "\r\n", "\n") != text {
		return "", fmt.Errorf("the app did not take the text: the field holds %q", clip(now.Value, maxValue))
	}
	return now.Value, nil
}

// expect waits for a text in the front window or in the one that is worked in.
func (w *worker) expect(ctx context.Context, text string) error {
	for until := time.Now().Add(expectMost); ; {
		front, err := see(ctx, w.sys, w.app, "")
		if err == nil && front.shows(text) {
			return nil
		}
		if here, err := look(ctx, w.sys, w.app, w.seen.window); err == nil && here.shows(text) {
			return nil
		}
		if time.Now().After(until) {
			if err != nil {
				return err
			}
			return fmt.Errorf("%q does not show", text)
		}
		if err := pause(ctx, settleEvery*2); err != nil {
			return err
		}
	}
}

// settle waits until the front window draws nothing new and returns it.
func (w *worker) settle(ctx context.Context) (view, error) {
	var before string
	for until := time.Now().Add(settleMost); ; {
		v, err := see(ctx, w.sys, w.app, "")
		if err != nil && time.Now().After(until) {
			return v, err
		}
		if now := v.text(""); err == nil {
			if now == before || time.Now().After(until) {
				return v, nil
			}
			before = now
		}
		if err := pause(ctx, settleEvery); err != nil {
			return v, err
		}
	}
}

// work does the steps in their order and stops at the first that does not go. None is done
// twice: one that seems to have failed may have worked.
func (w *worker) work(ctx context.Context, steps []step) (done int, err error) {
	for i, s := range steps {
		if ctx.Err() != nil {
			return i, context.Cause(ctx)
		}
		if err := w.do(ctx, s); err != nil {
			return i, err
		}
		if s.Do == doExpect || i == len(steps)-1 && !s.switches() {
			continue
		}
		if _, err := w.settle(ctx); err != nil {
			return i + 1, err
		}
		if s.Do == doPress {
			if err := w.switched(ctx, s); err != nil {
				return i, err
			}
		}
	}
	return len(steps), nil
}

// report says which steps were done, for the agent.
func report(steps []step, done int, failed error) string {
	var b strings.Builder
	for i, s := range steps {
		switch {
		case i < done:
			fmt.Fprintf(&b, "%d. done: %s\n", i+1, s)
		case i == done && failed != nil:
			fmt.Fprintf(&b, "%d. NOT DONE: %s\n   %s\n", i+1, s, strings.ReplaceAll(failed.Error(), "\n", "\n   "))
		default:
			fmt.Fprintf(&b, "%d. not begun: %s\n", i+1, s)
		}
	}
	if errors.Is(failed, ErrUnconfirmed) {
		b.WriteString("Look at the window before anything is done again.\n")
	}
	return b.String()
}
