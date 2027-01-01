//go:build integration && !darwin

package desktop

import "testing"

func startWindow(t *testing.T) string {
	t.Helper()
	t.Skip("this operating system has no adapter yet")
	return ""
}
