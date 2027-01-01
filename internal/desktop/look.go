package desktop

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const (
	// maxThings bounds what is read of a window, maxShown what the agent gets of it.
	maxThings = 1500
	maxShown  = 300
	maxName   = 120
	maxValue  = 300
	// maxTwins is how many things of one name are told apart in an answer.
	maxTwins = 8
	maxNear  = 5
)

// view is a window as the agent saw it: the number of a thing is its place in things, from 1.
type view struct {
	app    App
	window Window
	things []Element
	all    bool
}

// worthShowing leaves out what has nothing to say.
func worthShowing(e Element) bool {
	return e.Role == Secret || e.Role.fillable() || e.Name != "" || e.Value != ""
}

// private are words in the name of something that holds a secret and does not say so: a
// recovery code or a key is often shown in an ordinary field.
var private = strings.Split("password,passwords,passcode,passphrase,secret,recovery,backup code,backup codes,otp,2fa,mfa,one time,verification,security code,cvv,cvc,pin,api key,token,tokens,private key,seed phrase,card number,"+
	"credential,credentials,パスワード,暗証番号,密码,密碼,비밀번호,пароль,passwort,kennwort,contrasena,clave,mot de passe,senha,mat khau,ma xac,ma bao mat,ma khoi phuc,ma du phong,ma pin,khoa bi mat,so the", ",")

// secretive reports whether a name says that a secret is behind it.
func secretive(name string) bool {
	return hasWord(name, private)
}

// hasWord reports whether one of these words or groups of words stands in a text.
func hasWord(text string, words []string) bool {
	text = " " + strings.Join(strings.FieldsFunc(ui.FoldName(textutil.OneLine(text, 0)), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ") + " "
	return slices.ContainsFunc(words, func(w string) bool {
		if w = ui.FoldName(w); w != "" && []rune(w)[0] > firstUnspaced { // no spaces between words there
			return strings.Contains(text, w)
		}
		return strings.Contains(text, " "+w+" ")
	})
}

// firstUnspaced is about where the letters of Chinese, Japanese and Korean begin.
const firstUnspaced = 0x1100

// graveWords are on what deletes, sends or pays, and on what says yes to a question.
var graveWords = strings.Split("delete,remove,erase,trash,bin,empty,discard,clear all,reset,revert,replace,overwrite,don t save,uninstall,send,post,publish,share,submit,pay,buy,purchase,order,subscribe,unsubscribe,checkout,check out,book now,transfer,donate,call,accept,allow,authorize,ok,yes,confirm,continue,proceed,agree,sign out,log out,"+
	"xoa,thung rac,go bo,khong luu,thay the,dat lai,gui,dang,chia se,nop,thanh toan,tra tien,mua,dat hang,dat mua,dang ky,huy dang ky,chuyen tien,goi,chap nhan,cho phep,dong y,co,xac nhan,tiep tuc,dang xuat,"+
	"eliminar,borrar,enviar,publicar,pagar,comprar,aceptar,confirmar,supprimer,effacer,envoyer,publier,payer,acheter,accepter,confirmer,loschen,entfernen,senden,bezahlen,kaufen,akzeptieren,bestatigen,excluir,apagar,"+
	"削除,送信,投稿,支払,購入,はい,删除,刪除,发送,發送,发布,支付,购买,確認,确认,삭제,보내기,결제,구매,확인", ",")

// hidden stands in the place of a secret that an app shows as plain text.
const hidden = "(a secret, not read)"

// labelled gives a field without a name that of the text before it, and keeps what is secret
// from everybody. Nothing but a field is named so: the box of a list stands before its text
// as often as after it.
func labelled(things []Element) []Element {
	label, in := "", ""
	for i := range things {
		e := &things[i]
		before := ""
		if e.In == in {
			before = label
		}
		label, in = "", e.In
		if e.Role == Text {
			if len([]rune(e.Name)) <= maxLabel {
				label = e.Name
			}
			if e.Name = discreet(before, e.Name); strings.HasSuffix(e.Name, hidden) {
				label = ""
			}
		} else {
			e.Name = discreet("", e.Name)
		}
		e.In = discreet("", e.In)
		if e.Name == "" && e.Role.fillable() {
			e.Name, e.Lent = before, before != ""
		}
		if secretive(e.Name) || (e.Role.fillable() || e.Role == Other) && secretive(before) {
			if e.Value = ""; e.Role.fillable() {
				e.Role = Secret
			}
		}
		if e.Role == Secret {
			e.Value = ""
		}
	}
	return things
}

const (
	// maxLabel is the longest text that is taken for the label of what follows it.
	maxLabel = 40
	// between stands between the texts that make the name of a row.
	between = " · "
)

// discreet is a text without the secret in it: what follows a label such as "Recovery code",
// in a text of its own or in the same one. A whole sentence after it is none.
func discreet(before, text string) string {
	parts := strings.Split(text, between)
	for i, part := range parts {
		if secretive(before) && !sentence(before) && !sentence(part) && part != "" || secretive(part) && slices.ContainsFunc(digits.Get().FindAllString(part, -1), notYear) {
			parts[i] = hidden
		} else {
			for _, sep := range []string{":", "=", " is ", " là ", " – ", " — ", " - "} {
				head, rest, _ := strings.Cut(part, sep)
				if strings.TrimSpace(rest) != "" && len([]rune(head)) <= maxLabel && secretive(head) {
					parts[i] = strings.TrimRight(head+sep, " ") + " " + hidden
					break
				}
			}
		}
		if before = part; len([]rune(part)) > maxLabel {
			before = ""
		}
	}
	return strings.Join(parts, between)
}

// digits are enough of them in a row for a code.
var digits = textutil.Lazily(`\d[\d -]{2,}\d`)

// notYear keeps "change the password before 2027" readable.
func notYear(number string) bool {
	return len(number) != 4 || !strings.HasPrefix(number, "19") && !strings.HasPrefix(number, "20")
}

func sentence(s string) bool {
	s = strings.TrimSpace(s)
	return strings.Contains(s, " ") && strings.ContainsAny(s[len(s)-1:], ".!?")
}

// see reads the window of a that title names, or the front one.
func see(ctx context.Context, sys System, a App, title string) (view, error) {
	windows, err := sys.Windows(ctx, a)
	if err != nil {
		return view{}, err
	}
	if len(windows) == 0 {
		return view{}, fmt.Errorf("%s has no window open; desktop_open gives it one", a.Name)
	}
	w := windows[0]
	if title != "" {
		i := slices.IndexFunc(windows, func(w Window) bool { return sameName(title, w.Title) })
		if i < 0 {
			i = slices.IndexFunc(windows, func(w Window) bool { return strings.Contains(ui.FoldName(w.Title), ui.FoldName(title)) })
		}
		if i < 0 {
			return view{}, fmt.Errorf("%s has no window %q; it has %s", a.Name, title, quoted(windows))
		}
		w = windows[i]
	}
	return look(ctx, sys, a, w)
}

// look reads w, which has to be open still.
func look(ctx context.Context, sys System, a App, w Window) (view, error) {
	windows, err := sys.Windows(ctx, a)
	if err != nil {
		return view{}, err
	}
	i := slices.IndexFunc(windows, func(o Window) bool { return sys.Same(o.Handle, w.Handle) })
	if i < 0 {
		return view{}, fmt.Errorf("the window %q is not there any more", clip(w.Title, maxName))
	}
	w = windows[i]
	things, all, err := sys.Read(ctx, w, maxThings)
	if err != nil {
		return view{}, err
	}
	return view{app: a, window: w, things: slices.DeleteFunc(labelled(things), func(e Element) bool { return !worthShowing(e) }), all: all}, nil
}

const (
	// maxSaid is the most text beside a thing that a question shows, and maxBeside how many
	// texts, and how many boxes, on each side of one that stands in no group.
	maxSaid   = 1500
	maxBeside = 3
)

// beside is what the texts and the fields around a thing say: a dialog asks there what its OK
// means, and the name of a letter stands there and not on the button that deletes it. Of a
// group it is all, and where that says nothing, what is nearest in the window. What the steps
// before it write and switch themselves is left out: the question has that already. For what
// does something at a press the boxes around it count as well: they say how it is done.
func (v view) beside(e Element, sys System, written []Element) []Element {
	at := slices.IndexFunc(v.things, func(o Element) bool { return sys.Same(o.Handle, e.Handle) })
	if at < 0 {
		return nil
	}
	telling := func(t Element) bool {
		switch t.Role {
		case Text:
			return true
		case CheckBox, Choice:
			return (e.Role == Button || e.Role == Link) && t.Name != "" && (t.Value == isOn || t.Role == CheckBox)
		}
		return t.Role.fillable() && t.Value != ""
	}
	around := func(here func(Element) bool) (before, after []Element) {
		for i, t := range v.things {
			switch {
			case i == at || !here(t) || !telling(t):
			case slices.ContainsFunc(written, func(o Element) bool { return sys.Same(o.Handle, t.Handle) }):
			case i < at:
				before = append(before, t)
			default:
				after = append(after, t)
			}
		}
		return before, after
	}
	before, after := around(func(t Element) bool { return t.In == e.In })
	if len(before)+len(after) == 0 && e.In != "" {
		before, after = around(func(Element) bool { return true })
	} else if e.In != "" {
		return append(before, after...)
	}
	slices.Reverse(before)
	before = nearest(before)
	slices.Reverse(before)
	return append(before, nearest(after)...)
}

// nearest keeps the first few texts and the first few boxes of things: a row of boxes does
// not push out what the letter is called.
func nearest(things []Element) []Element {
	var out []Element
	texts, boxes := 0, 0
	for _, t := range things {
		n := &texts
		if t.Role == CheckBox || t.Role == Choice {
			n = &boxes
		}
		if *n++; *n <= maxBeside {
			out = append(out, t)
		}
	}
	return out
}

// chosen says which rows are chosen in the window: a menu or a button may act on those, and
// they can be far from it.
func (v view) chosen() string {
	var names []string
	for _, t := range v.things {
		if t.Role == Row && t.Value == rowChosen {
			names = append(names, fmt.Sprintf("%q", clip(t.Name, maxName)))
		}
	}
	switch {
	case len(names) == 0:
		return ""
	case len(names) > maxNear:
		return fmt.Sprintf(", with %d rows chosen, the first of them %s", len(names), names[0])
	}
	return ", with the row " + strings.Join(names, " and ") + " chosen"
}

// said is what things say, in a line.
func said(things []Element) string {
	var b []string
	for _, t := range things {
		switch {
		case t.Role == Text || t.Role == Row || t.Value == "":
			b = append(b, whole(t.Name))
		case t.Name == "":
			b = append(b, whole(t.Value))
		default:
			b = append(b, whole(t.Name)+" = "+whole(t.Value))
		}
	}
	return strings.Join(b, between)
}

// which tells a thing without a name from others, and one of several that look the same: the
// question has to say which Delete.
func (v view) which(e Element, sys System) (string, error) {
	number, all, mine := 0, 0, ""
	places := map[string]int{}
	for i, t := range v.things {
		if !same(t, e) {
			continue
		}
		all++
		place := v.place(i)
		places[place]++
		if sys.Same(t.Handle, e.Handle) {
			number, mine = all, place
		}
	}
	switch {
	case all < 2 && e.Name != "":
		return "", nil
	case all < 2:
		return mine, nil
	case mine == "" || places[mine] > 1:
		return "", fmt.Errorf("%d things look the same as %q, and nothing beside them says which is which, so the user could not know what they agree to", all, clip(e.Name, maxName))
	}
	return fmt.Sprintf(", number %d of %d that look the same%s", number, all, mine), nil
}

// cannotTell is said of a thing that stands between two others.
const cannotTell = "kode cannot tell to which of them it belongs"

// place says between which texts of its group a thing stands. Whether the one before it or
// the one after it is about the thing nobody can tell from their order, so neither is said
// to be its name.
func (v view) place(at int) string {
	mark := func(things []Element, last bool) string {
		found := ""
		for _, t := range things {
			if t.In != v.things[at].In || t.Role != Text && t.Role != Row && (!t.Role.fillable() || t.Value == "") {
				continue
			}
			if found = clip(said([]Element{t}), maxName); !last {
				break
			}
		}
		return found
	}
	before, after := mark(v.things[:at], true), mark(v.things[at+1:], false)
	switch {
	case before != "" && after != "":
		return fmt.Sprintf(", between %q and %q (%s)", before, after, cannotTell)
	case before != "":
		return fmt.Sprintf(", after %q", before)
	case after != "":
		return fmt.Sprintf(", before %q", after)
	}
	return ""
}

func quoted(windows []Window) string {
	names := make([]string, 0, maxNear)
	for _, w := range windows[:min(len(windows), maxNear)] {
		names = append(names, fmt.Sprintf("%q", clip(w.Title, maxName)))
	}
	return strings.Join(names, ", ")
}

func clip(s string, most int) string { return textutil.OneLine(s, most) }

// line is a thing as the agent reads it. What a secret field holds is not in an Element.
func line(n int, e Element) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%d] %s", n, e.Role)
	if e.Name != "" {
		fmt.Fprintf(&b, " %q", clip(e.Name, maxName))
	}
	if e.Value != "" && e.Value != e.Name {
		fmt.Fprintf(&b, " = %q", clip(e.Value, maxValue))
	}
	if !e.Enabled && (e.Role.pressable() || e.Role.fillable()) {
		b.WriteString(" (off)")
	}
	return b.String()
}

// String is the window for the agent. With under, only what belongs to the group of that name.
func (v view) text(under string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s, window %q\n", v.app.Name, clip(v.window.Title, maxName))
	group, shown, left := "", 0, 0
	for i, e := range v.things {
		if under != "" && !strings.Contains(ui.FoldName(e.In), ui.FoldName(under)) {
			continue
		}
		if shown == maxShown {
			left++
			continue
		}
		if e.In != group {
			group = e.In
			fmt.Fprintf(&b, "in %q:\n", clip(cmp.Or(group, v.window.Title), maxName))
		}
		b.WriteString(line(i+1, e))
		b.WriteByte('\n')
		shown++
	}
	switch {
	case shown == 0 && under != "":
		fmt.Fprintf(&b, "nothing stands in a group named %q\n", under)
	case shown == 0:
		b.WriteString("this window shows nothing that kode can read\n")
	case left > 0:
		fmt.Fprintf(&b, "%d more are left out; name a group with \"under\" to see those in it\n", left)
	case !v.all:
		b.WriteString("the window holds more than kode reads\n")
	}
	return b.String()
}

// plainName is a name without what nobody sees, in small letters, and without the dots or the
// colon at its end.
func plainName(s string) string {
	return strings.TrimRight(strings.ToLower(norm.NFC.String(textutil.OneLine(s, 0))), ".…: ")
}

// sameName reports whether asked means a thing that is named has. Who types no accents means
// the letters alone; with one, "mới" is not "mời".
func sameName(asked, has string) bool {
	a, h := plainName(asked), plainName(has)
	return a == h || ui.FoldName(a) == a && a == ui.FoldName(h)
}

// errNotOne is why a name does not say which thing is meant.
type errNotOne struct{ why string }

func (e errNotOne) Error() string { return e.why }

// find returns the one thing of that name for which fits is true. Two are never guessed
// between: pressing the wrong one cannot be taken back.
func (v view) find(name string, fits func(Role) bool) (Element, error) {
	var found, unfit []int
	for i, e := range v.things {
		if !sameName(name, e.Name) {
			continue
		}
		if fits(e.Role) {
			found = append(found, i)
		} else {
			unfit = append(unfit, i)
		}
	}
	switch {
	case len(found) == 1:
		return v.things[found[0]], nil
	case len(found) > 1:
		return Element{}, errNotOne{fmt.Sprintf("%d things are named %q, so nothing was done. Give the number of one:\n%s", len(found), name, v.list(found))}
	case len(unfit) > 0:
		return Element{}, errNotOne{"what is named so is of another sort:\n" + v.list(unfit)}
	}
	if near := v.near(ui.FoldName(plainName(name)), fits); len(near) > 0 {
		return Element{}, errNotOne{fmt.Sprintf("nothing here is named %q. Names like it:\n%s", name, v.list(near))}
	}
	return Element{}, errNotOne{fmt.Sprintf("nothing here is named %q", name)}
}

func (v view) list(which []int) string {
	var rows []string
	for _, i := range which[:min(len(which), maxTwins)] {
		e, row := v.things[i], line(i+1, v.things[i])
		if e.In != "" {
			row += fmt.Sprintf(" in %q", clip(e.In, maxName))
		}
		rows = append(rows, row)
	}
	return strings.Join(rows, "\n")
}

// near are things whose name has a word of bare in it.
func (v view) near(bare string, fits func(Role) bool) []int {
	var out []int
	words := strings.Fields(bare)
	for i, e := range v.things {
		name := ui.FoldName(plainName(e.Name))
		if name != "" && fits(e.Role) && slices.ContainsFunc(words, func(w string) bool { return len(w) > 2 && strings.Contains(name, w) }) {
			if out = append(out, i); len(out) == maxNear {
				break
			}
		}
	}
	return out
}

// shows reports whether text stands anywhere in the window.
func (v view) shows(text string) bool {
	want := ui.FoldName(strings.Join(strings.Fields(text), " "))
	has := func(s string) bool { return strings.Contains(strings.Join(strings.Fields(ui.FoldName(s)), " "), want) }
	return has(v.window.Title) || slices.ContainsFunc(v.things, func(e Element) bool { return has(e.Name) || has(e.Value) })
}

// pause waits for d unless ctx ends.
func pause(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}
