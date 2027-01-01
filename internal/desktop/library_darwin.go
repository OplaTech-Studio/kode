package desktop

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// ref is an object of Core Foundation, and 0 for none.
type ref uintptr

// What the accessibility interface answers.
const (
	axOK                = 0
	axInvalidElement    = -25202
	axCannotComplete    = -25204
	axNotSupported      = -25205
	axActionUnsupported = -25206
	axNoValue           = -25212
)

const utf8Encoding = 0x08000100

type cfRange struct{ at, length int }

type cgSize struct{ width, height float64 }

// library is what is called of the system. It is opened at the first use: that takes 25 ms,
// which the start of kode does not have.
type library struct {
	trusted           func() bool
	application       func(pid int32) ref
	everywhere        func() ref
	setTimeout        func(element ref, seconds float32) int32
	attribute         func(element, name ref, value *ref) int32
	attributes        func(element, names ref, options uint32, values *ref) int32
	setAttribute      func(element, name, value ref) int32
	settable          func(element, name ref, yes *bool) int32
	perform           func(element, action ref) int32
	actions           func(element ref, names *ref) int32
	valueOf           func(value ref, kind uint32, into unsafe.Pointer) bool
	displayName       func(url ref, name *ref) int32
	session           func() ref
	release           func(ref)
	retain            func(ref) ref
	typeOf            func(ref) uint
	equal             func(a, b ref) bool
	urlText           func(url ref) ref
	urlType           func() uint
	stringType        func() uint
	arrayType         func() uint
	booleanType       func() uint
	numberType        func() uint
	elementType       func() uint
	valueType         func() uint
	newString         func(allocator ref, bytes unsafe.Pointer, length int, encoding uint32, external bool) ref
	stringLength      func(ref) int
	stringBytes       func(s ref, r cfRange, encoding uint32, loss uint8, external bool, into unsafe.Pointer, most int, used *int) int
	newArray          func(allocator ref, values unsafe.Pointer, count int, callbacks uintptr) ref
	arrayLength       func(ref) int
	arrayAt           func(array ref, i int) ref
	booleanValue      func(ref) bool
	numberValue       func(number ref, kind int, into unsafe.Pointer) bool
	newURL            func(allocator ref, path unsafe.Pointer, length int, directory bool) ref
	newBundle         func(allocator, url ref) ref
	bundleID          func(bundle ref) ref
	bundleValue       func(bundle, key ref) ref
	dictionaryValue   func(dictionary, key ref) ref
	yes, arrayOfThese uintptr // constants

	allPIDs func(into unsafe.Pointer, size int32) int32
	pidPath func(pid int32, into unsafe.Pointer, size uint32) int32
}

const frameworks = "/System/Library/Frameworks/"

var open = sync.OnceValues(func() (lib *library, err error) {
	lib = &library{}
	for path, functions := range map[string]map[string]any{
		frameworks + "ApplicationServices.framework/ApplicationServices": {
			"AXIsProcessTrusted": &lib.trusted, "AXUIElementCreateApplication": &lib.application, "AXUIElementCreateSystemWide": &lib.everywhere,
			"AXUIElementSetMessagingTimeout": &lib.setTimeout, "AXUIElementCopyAttributeValue": &lib.attribute, "AXUIElementCopyMultipleAttributeValues": &lib.attributes,
			"AXUIElementSetAttributeValue": &lib.setAttribute, "AXUIElementIsAttributeSettable": &lib.settable, "AXUIElementPerformAction": &lib.perform,
			"AXUIElementCopyActionNames": &lib.actions, "AXUIElementGetTypeID": &lib.elementType, "AXValueGetTypeID": &lib.valueType, "AXValueGetValue": &lib.valueOf,
			"CGSessionCopyCurrentDictionary": &lib.session,
		},
		frameworks + "CoreServices.framework/CoreServices": {"LSCopyDisplayNameForURL": &lib.displayName},
		frameworks + "CoreFoundation.framework/CoreFoundation": {
			"CFRelease": &lib.release, "CFRetain": &lib.retain, "CFGetTypeID": &lib.typeOf, "CFEqual": &lib.equal, "CFURLGetString": &lib.urlText, "CFURLGetTypeID": &lib.urlType, "CFStringGetTypeID": &lib.stringType, "CFArrayGetTypeID": &lib.arrayType,
			"CFBooleanGetTypeID": &lib.booleanType, "CFNumberGetTypeID": &lib.numberType, "CFStringCreateWithBytes": &lib.newString, "CFStringGetLength": &lib.stringLength,
			"CFStringGetBytes": &lib.stringBytes, "CFArrayCreate": &lib.newArray, "CFArrayGetCount": &lib.arrayLength, "CFArrayGetValueAtIndex": &lib.arrayAt,
			"CFBooleanGetValue": &lib.booleanValue, "CFNumberGetValue": &lib.numberValue, "CFURLCreateFromFileSystemRepresentation": &lib.newURL,
			"CFBundleCreate": &lib.newBundle, "CFBundleGetIdentifier": &lib.bundleID, "CFBundleGetValueForInfoDictionaryKey": &lib.bundleValue, "CFDictionaryGetValue": &lib.dictionaryValue,
		},
		"/usr/lib/libproc.dylib": {"proc_listallpids": &lib.allPIDs, "proc_pidpath": &lib.pidPath},
	} {
		if err := load(path, functions); err != nil {
			return nil, err
		}
	}
	cf, err := purego.Dlopen(frameworks+"CoreFoundation.framework/CoreFoundation", purego.RTLD_LAZY)
	if err != nil {
		return nil, err
	}
	yes, err := purego.Dlsym(cf, "kCFBooleanTrue")
	if err != nil {
		return nil, err
	}
	lib.yes = yes
	lib.arrayOfThese, err = purego.Dlsym(cf, "kCFTypeArrayCallBacks")
	if err != nil {
		return nil, err
	}
	// An app that hangs holds kode up for so long with each question.
	all := lib.everywhere()
	defer lib.release(all)
	lib.setTimeout(all, 2)
	return lib, nil
})

// load fills in the functions of one library. purego panics at one that is not there.
func load(path string, functions map[string]any) error {
	h, err := purego.Dlopen(path, purego.RTLD_LAZY)
	if err != nil {
		return err
	}
	for name, into := range functions {
		at, err := purego.Dlsym(h, name)
		if err != nil {
			return fmt.Errorf("this version of the system has no %s", name)
		}
		purego.RegisterFunc(into, at)
	}
	return nil
}

// text makes a string of the system. Whoever asks for it releases it.
func (l *library) text(s string) ref {
	if s == "" {
		return l.newString(0, nil, 0, utf8Encoding, false)
	}
	b := []byte(s)
	return l.newString(0, unsafe.Pointer(&b[0]), len(b), utf8Encoding, false)
}

// address is where a link leads.
func (l *library) address(url ref) string {
	if url == 0 || l.typeOf(url) != l.urlType() {
		return l.string(url)
	}
	return l.string(l.urlText(url))
}

// maxText bounds what is read of one text of an app, in its own characters.
const maxText = 20000

// string reads a text, "" for anything else.
func (l *library) string(s ref) string {
	if s == 0 || l.typeOf(s) != l.stringType() {
		return ""
	}
	n := min(l.stringLength(s), maxText)
	if n == 0 {
		return ""
	}
	buf := make([]byte, 3*n)
	var used int
	l.stringBytes(s, cfRange{0, n}, utf8Encoding, '?', false, unsafe.Pointer(&buf[0]), len(buf), &used)
	return string(buf[:used])
}

func (l *library) array(a ref) []ref {
	if a == 0 || l.typeOf(a) != l.arrayType() {
		return nil
	}
	out := make([]ref, l.arrayLength(a))
	for i := range out {
		out[i] = l.arrayAt(a, i)
	}
	return out
}

func (l *library) truth(b ref) bool {
	return b != 0 && l.typeOf(b) == l.booleanType() && l.booleanValue(b)
}

// shown is a value as a person reads it: a text, a number, or whether something is on.
func (l *library) shown(v ref) string {
	if v == 0 {
		return ""
	}
	switch l.typeOf(v) {
	case l.stringType():
		return l.string(v)
	case l.booleanType():
		return map[bool]string{true: "on", false: "off"}[l.booleanValue(v)]
	case l.numberType():
		var f float64
		if l.numberValue(v, 13 /* kCFNumberDoubleType */, unsafe.Pointer(&f)) {
			return fmt.Sprintf("%g", f)
		}
	}
	return ""
}

// constant reads the object that a constant of the system stands for.
func constant(at uintptr) ref { return **(**ref)(unsafe.Pointer(&at)) }

// node is an element of an app, kept for as long as somebody has it.
type node struct {
	lib *library
	at  ref
}

// keep takes an element that belongs to an array or to another element.
func (l *library) keep(at ref) *node {
	n := &node{l, l.retain(at)}
	runtime.AddCleanup(n, func(at ref) { l.release(at) }, n.at)
	return n
}

// axError is what an answer of the accessibility interface means here.
func axError(code int32) error {
	switch code {
	case axOK:
		return nil
	case axInvalidElement:
		return ErrGone
	case axCannotComplete:
		return ErrUnconfirmed
	case axNotSupported, axActionUnsupported, axNoValue:
		return errors.New("the app does not let this be done from outside")
	}
	return fmt.Errorf("the app refused it (%d)", code)
}
