package desktop

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"unsafe"
)

// Here is the desktop of this computer.
func Here() System { return mac{} }

// mac works through the accessibility interface of macOS, the one that is made for people
// who cannot see the screen: each thing of a window says what it is, and is pressed without
// the pointer. Nothing that is not public is used.
type mac struct{}

// Abilities implements System.
func (mac) Abilities() Ability { return CanOpenApps | CanOpenFolders | CanUseMenus }

// Ready implements System.
func (mac) Ready(context.Context) error {
	lib, err := open()
	if err != nil {
		return err
	}
	if !lib.trusted() {
		return errors.New("macOS does not let this terminal program work in other apps yet. Ask the user to turn it on in " +
			"System Settings > Privacy & Security > Accessibility for the program that kode runs in, and to start that program again")
	}
	if at := lib.session(); at != 0 {
		defer lib.release(at)
		key := lib.text("CGSSessionScreenIsLocked")
		defer lib.release(key)
		if lib.truth(lib.dictionaryValue(at, key)) {
			return errors.New("the screen is locked, and kode works in no app then")
		}
	}
	return nil
}

// What is asked of each element at once.
var asked = []string{"AXRole", "AXSubrole", "AXTitle", "AXDescription", "AXValue", "AXEnabled", "AXPlaceholderValue", "AXHelp", "AXSize", "AXTitleUIElement", "AXChildren", "AXVisibleChildren", "AXVisibleRows", "AXSelected", "AXURL"}

const (
	aRole = iota
	aSubrole
	aTitle
	aDescription
	aValue
	aEnabled
	aPlaceholder
	aHelp
	aSize
	aTitleElement
	aChildren
	aVisibleChildren
	aVisibleRows
	aSelected
	aURL
)

var askedNames = sync.OnceValue(func() ref {
	lib, err := open()
	if err != nil {
		return 0
	}
	names := make([]ref, len(asked))
	for i, n := range asked {
		names[i] = lib.text(n)
	}
	return lib.newArray(0, unsafe.Pointer(&names[0]), len(names), lib.arrayOfThese)
})

// answers are the attributes of one element, until done is called.
type answers struct {
	lib  *library
	all  ref
	each []ref
}

func (l *library) ask(at ref) (answers, error) {
	var all ref
	if err := axError(l.attributes(at, askedNames(), 0, &all)); err != nil {
		return answers{}, err
	}
	return answers{l, all, l.array(all)}, nil
}

func (a answers) done() { a.lib.release(a.all) }

// at is one of them, 0 when the element has none or its value is an error.
func (a answers) at(i int) ref {
	if i >= len(a.each) {
		return 0
	}
	if v := a.each[i]; v != 0 && a.lib.typeOf(v) != a.lib.valueType() {
		return v
	}
	return 0
}

func (a answers) string(i int) string { return a.lib.string(a.at(i)) }

// drawn is false for what takes no room in the window: hidden things answer, too.
func (a answers) drawn() bool {
	var size cgSize
	if aSize >= len(a.each) || a.lib.typeOf(a.each[aSize]) != a.lib.valueType() || !a.lib.valueOf(a.each[aSize], 2 /* kAXValueCGSizeType */, unsafe.Pointer(&size)) {
		return true // it does not say
	}
	return size.width >= 1 && size.height >= 1
}

var rolesByName = map[string]Role{
	"AXButton": Button, "AXDisclosureTriangle": Button, "AXLink": Link, "AXCheckBox": CheckBox, "AXSwitch": CheckBox, "AXRadioButton": Choice, "AXTextField": Field, "AXTextArea": Field,
	"AXStaticText": Text, "AXHeading": Text, "AXRow": Row, "AXMenuItem": MenuItem,
}

func (a answers) role() Role {
	r := rolesByName[a.string(aRole)]
	if r == Field {
		// What does not say plainly that it is an ordinary field counts as one for a password.
		sub := a.at(aSubrole)
		if sub != 0 && (a.lib.typeOf(sub) != a.lib.stringType() || a.lib.string(sub) == "AXSecureTextField") {
			return Secret
		}
	}
	return r
}

// element reads what at is. A secret field keeps its value to itself.
func (l *library) element(at ref, a answers, in string) Element {
	e := Element{Role: a.role(), In: in, Enabled: true}
	e.Name = cmp.Or(a.string(aTitle), a.string(aDescription))
	if e.Name == "" && a.at(aTitleElement) != 0 {
		var v ref
		name := l.text("AXValue")
		if l.attribute(a.at(aTitleElement), name, &v) == axOK {
			e.Name = l.string(v)
			l.release(v)
		}
		l.release(name)
	}
	e.Name = cmp.Or(e.Name, a.string(aPlaceholder))
	if v := a.at(aEnabled); v != 0 {
		e.Enabled = l.truth(v)
	}
	switch e.Role {
	case Secret:
	case CheckBox, Choice:
		e.Value = map[string]string{"0": isOff, "1": isOn, "2": "mixed"}[l.shown(a.at(aValue))]
	case Text:
		e.Name = cmp.Or(l.shown(a.at(aValue)), e.Name)
	case Row:
		if l.truth(a.at(aSelected)) {
			e.Value = rowChosen
		}
		e.Name = cmp.Or(e.Name, l.textBelow(a, 3))
	case Button, Link:
		e.Name = cmp.Or(e.Name, l.textBelow(a, 2), a.string(aHelp))
		if e.Role == Link {
			e.To = l.address(a.at(aURL))
		}
	default:
		e.Value = l.shown(a.at(aValue))
	}
	e.Handle = l.keep(at)
	return e
}

// maxRowText is how much of the texts in a row makes its name.
const maxRowText = 100

// textBelow is what stands in an element that has no name of its own.
func (l *library) textBelow(a answers, deep int) string {
	var parts []string
	size := 0
	for _, kid := range l.array(a.at(aChildren)) {
		k, err := l.ask(kid)
		if err != nil {
			continue
		}
		t := ""
		switch r := k.role(); {
		case r == Secret || r == Field: // what it holds may be nobody's business
		case r == Text:
			t = cmp.Or(l.shown(k.at(aValue)), k.string(aTitle), k.string(aDescription))
		case deep > 0:
			t = cmp.Or(k.string(aTitle), k.string(aDescription), l.textBelow(k, deep-1))
		}
		k.done()
		if t = strings.TrimSpace(t); t != "" {
			parts, size = append(parts, t), size+len(t)
		}
		if size > maxRowText {
			break
		}
	}
	return strings.Join(parts, " · ")
}

// reader walks through a window.
type reader struct {
	lib    *library
	ctx    context.Context
	limit  int
	things []Element
	cut    bool
}

// groups give what stands in them a place to be told apart by.
var groups = map[string]string{"AXToolbar": "toolbar", "AXSheet": "dialog", "AXGroup": "", "AXRow": "", "AXCell": "", "AXTabGroup": "", "AXList": "", "AXOutline": "", "AXTable": "", "AXRadioGroup": "", "AXScrollArea": "", "AXSplitGroup": "", "AXPopover": "popover"}

const maxDeep = 60

func (r *reader) walk(at ref, in string, deep int) {
	if r.ctx.Err() != nil || len(r.things) >= r.limit || deep > maxDeep {
		r.cut = true
		return
	}
	a, err := r.lib.ask(at)
	if err != nil {
		r.cut = r.cut || errors.Is(err, ErrUnconfirmed)
		return
	}
	defer a.done()
	if !a.drawn() {
		return
	}
	e := r.lib.element(at, a, in)
	role := a.string(aRole)
	fallback, group := groups[role]
	if !group || e.Role == Row {
		r.things = append(r.things, e)
	}
	if e.Role == Button || e.Role == Link || e.Role == Text || e.Role == Secret {
		return // its name has what stands in it
	}
	if group {
		in = cmp.Or(e.Name, fallback, in)
	}
	for _, kid := range r.below(a) {
		r.walk(kid, in, deep+1)
	}
}

// below is what can be seen of the children: a list may have thousands.
func (r *reader) below(a answers) []ref {
	all := r.lib.array(a.at(aChildren))
	if rows := r.lib.array(a.at(aVisibleRows)); len(rows) > 0 {
		return rows
	}
	if len(all) > 200 {
		if seen := r.lib.array(a.at(aVisibleChildren)); len(seen) > 0 {
			return seen
		}
	}
	return all
}

// attributeOf copies one attribute. Whoever asks for it releases it.
func (l *library) attributeOf(at ref, name string) (ref, error) {
	n := l.text(name)
	defer l.release(n)
	var v ref
	err := axError(l.attribute(at, n, &v))
	return v, err
}

// Same implements System.
func (mac) Same(a, b any) bool {
	x, y := a.(*node), b.(*node)
	return x.lib.equal(x.at, y.at)
}

// Windows implements System.
func (mac) Windows(_ context.Context, a App) ([]Window, error) {
	lib, err := open()
	if err != nil || a.PID == 0 {
		return nil, err
	}
	app := lib.application(int32(a.PID))
	defer lib.release(app)
	all, err := lib.attributeOf(app, "AXWindows")
	if err != nil {
		if errors.Is(err, ErrUnconfirmed) {
			return nil, errors.New(a.Name + " does not answer now")
		}
		return nil, nil
	}
	defer lib.release(all)
	// An app need not have either. With a small panel open they differ, and some items of the
	// menus act on the one and some on the other.
	front, _ := lib.attributeOf(app, "AXFocusedWindow")
	main, _ := lib.attributeOf(app, "AXMainWindow")
	for _, w := range []ref{front, main} {
		if w != 0 {
			defer lib.release(w)
		}
	}
	front, main = cmp.Or(front, main), cmp.Or(main, front)
	var out []Window
	for _, w := range lib.array(all) {
		title, _ := lib.attributeOf(w, "AXTitle") // a window need not have one
		one := Window{Title: lib.string(title), Menus: front != 0 && lib.equal(w, front) && lib.equal(w, main), Handle: lib.keep(w)}
		if front != 0 && lib.equal(w, front) {
			out = slices.Insert(out, 0, one)
		} else {
			out = append(out, one)
		}
		if title != 0 {
			lib.release(title)
		}
	}
	return out, nil
}

// Read implements System.
func (mac) Read(ctx context.Context, w Window, limit int) ([]Element, bool, error) {
	n := w.Handle.(*node)
	r := &reader{lib: n.lib, ctx: ctx, limit: limit}
	a, err := n.lib.ask(n.at)
	if err != nil {
		return nil, false, err
	}
	defer a.done()
	for _, kid := range n.lib.array(a.at(aChildren)) {
		r.walk(kid, "", 0)
	}
	return r.things, !r.cut, ctx.Err()
}

// Now implements System.
func (mac) Now(_ context.Context, e Element) (Element, error) {
	n := e.Handle.(*node)
	a, err := n.lib.ask(n.at)
	if err != nil {
		return Element{}, err
	}
	defer a.done()
	if a.string(aRole) == "" || !a.drawn() && e.Role != MenuItem {
		return Element{}, ErrGone
	}
	return n.lib.element(n.at, a, n.lib.placeOf(n.at)), nil
}

// placeOf is the name of the nearest group around an element, as reader.walk gives it: the
// same button can come to stand in the row of something else.
func (l *library) placeOf(at ref) string {
	here := l.keep(at)
	for range maxDeep {
		up, err := l.attributeOf(here.at, "AXParent")
		if err != nil || up == 0 {
			return ""
		}
		here = l.keep(up)
		l.release(up)
		a, err := l.ask(here.at)
		if err != nil {
			return ""
		}
		role := a.string(aRole)
		fallback, group := groups[role]
		name := ""
		if group {
			name = cmp.Or(l.element(here.at, a, "").Name, fallback)
		}
		a.done()
		if name != "" || role == "AXWindow" {
			return name
		}
	}
	return ""
}

// Press implements System.
func (mac) Press(_ context.Context, e Element) error {
	n := e.Handle.(*node)
	if e.Role == Row {
		return n.set("AXSelected", ref(constant(n.lib.yes)))
	}
	action := n.lib.text("AXPress")
	defer n.lib.release(action)
	return axError(n.lib.perform(n.at, action))
}

func (n *node) set(attribute string, value ref) error {
	name := n.lib.text(attribute)
	defer n.lib.release(name)
	var can bool
	if err := axError(n.lib.settable(n.at, name, &can)); err != nil {
		return err
	}
	if !can {
		return errors.New("the app does not let this be changed from outside")
	}
	return axError(n.lib.setAttribute(n.at, name, value))
}

// Fill implements System.
func (mac) Fill(_ context.Context, e Element, text string) error {
	n := e.Handle.(*node)
	v := n.lib.text(text)
	defer n.lib.release(v)
	return n.set("AXValue", v)
}

// The first two menus are the same in every app, in any language. The first shuts the computer
// down and opens its settings, so it is left out. What opens further out of the second hands
// things to other programs.
const (
	systemMenu = 0
	ownMenu    = 1
)

// Menu implements System. The menus are not opened: an open one takes the keyboard.
func (mac) Menu(_ context.Context, a App, path []string) (Element, []string, error) {
	lib, err := open()
	if err != nil {
		return Element{}, nil, err
	}
	app := lib.application(int32(a.PID))
	defer lib.release(app)
	at, err := lib.attributeOf(app, "AXMenuBar")
	if err != nil {
		return Element{}, nil, err
	}
	defer lib.release(at)
	here, own := lib.keep(at), false
	var titles []string
	for i, name := range path {
		after := strings.Join(append([]string{a.Name}, path[:i]...), " > ")
		if own && i > 1 {
			return Element{}, nil, errNotOne{"what opens out of " + after + " leads to other programs, where kode does not go"}
		}
		items, known := lib.itemsOf(here, name, i == 0)
		switch len(items) {
		case 0:
			return Element{}, nil, errNotOne{"no menu leads to " + strings.Join(path, " > ") + "; after " + after + " there is " + strings.Join(known, ", ")}
		case 1:
		default:
			return Element{}, nil, errNotOne{"several items after " + after + " are named like " + name + ", so none was taken"}
		}
		here, titles = items[0].node, append(titles, items[0].title)
		if i == 0 {
			own = items[0].at == ownMenu
		}
	}
	ans, err := lib.ask(here.at)
	if err != nil {
		return Element{}, nil, err
	}
	defer ans.done()
	return lib.element(here.at, ans, ""), titles, nil
}

// menuItem is one of a menu, and its place there.
type menuItem struct {
	*node
	title string
	at    int
}

// itemsOf finds name right below a menu, and says what else there is.
func (l *library) itemsOf(menu *node, name string, top bool) (found []menuItem, known []string) {
	a, err := l.ask(menu.at)
	if err != nil {
		return nil, nil
	}
	defer a.done()
	for i, kid := range l.array(a.at(aChildren)) {
		k, err := l.ask(kid)
		if err != nil {
			continue
		}
		switch title := k.string(aTitle); {
		case k.string(aRole) == "AXMenu": // the menu that a title opens
			more, others := l.itemsOf(l.keep(kid), name, false)
			found, known = append(found, more...), append(known, others...)
		case top && i == systemMenu || title == "":
		case sameName(name, title):
			found = append(found, menuItem{l.keep(kid), title, i})
		default:
			known = append(known, title)
		}
		k.done()
	}
	return found, known
}
