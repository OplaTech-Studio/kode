//go:build !darwin

package desktop

// Here is nil: this operating system has no adapter yet. One more file with a System is all
// that it takes, and the tests of contract_test.go say when it is right.
func Here() System { return nil }

// ByCommand reports whether a shell command works in the apps of the user past the tools of
// this package.
func ByCommand(string) bool { return false }
