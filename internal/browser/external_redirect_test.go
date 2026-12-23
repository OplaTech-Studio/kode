package browser

import "testing"

func TestStaysOnTheWeb(t *testing.T) {
	t.Parallel()
	for location, want := range map[string]bool{
		"/next":                  true,
		"next?to=mail":           true,
		"//other.example/x":      true,
		"https://other.example/": true,
		"HTTP://other.example/":  true,
		"x-kode-test-noapp:a":    false,
		"X-Kode-Test-Noapp:a":    false,
		"x-kode\t-test-noapp:a":  false,
		"data:text/html,x":       false,
		"file:///etc/passwd":     false,
		"intent://scan/#Intent;": false,
		"1x-kode-test-noapp:a":   false,
	} {
		if got := staysOnTheWeb(location); got != want {
			t.Errorf("staysOnTheWeb(%q) = %v, want %v", location, got, want)
		}
	}
}
