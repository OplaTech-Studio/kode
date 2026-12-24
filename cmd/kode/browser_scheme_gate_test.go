package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// applicationAddress matches an address Chrome or macOS hands to an application.
var applicationAddress = regexp.MustCompile(`(?i)\b(mailto|tel|sms|facetime(-audio)?|s?news|webcal|itms-apps|x-apple\.[a-z.]+):[^\s"']`)

// openDetectorRule is the sandbox rule that kills Chrome before it opens anything.
const openDetectorRule = "(deny lsopen"

// testsNamingApplications returns, sorted, the sources that hold such an address
// without running Chrome under the detector.
func testsNamingApplications(sources map[string]string) []string {
	var found []string
	for name, src := range sources {
		if applicationAddress.MatchString(src) && !strings.Contains(src, openDetectorRule) {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// A browser test that names such an address opens the developer's own
// application when the protection it tests is broken or missing.
func TestBrowserTestsOpenNoApplication(t *testing.T) {
	t.Parallel()
	paths, err := filepath.Glob("../../internal/browser/*_test.go")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no browser tests found: %v", err)
	}
	sources := map[string]string{}
	for _, path := range paths {
		src, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		sources[path] = string(src)
	}
	for _, path := range testsNamingApplications(sources) {
		t.Errorf("%s names an address that opens an application: use a scheme nothing registers, "+
			"or run Chrome under the open detector", path)
	}
}

func TestBrowserSchemeGateCatchesNewTests(t *testing.T) {
	t.Parallel()
	got := testsNamingApplications(map[string]string{
		"page_test.go":     "page := `<script>location.href=\"mailto:a@b.invalid\"</script>`",
		"upper_test.go":    `address := "TEL:123"`,
		"settings_test.go": `address := "x-apple.systempreferences:com.apple.preference"`,
		"safe_test.go":     `address := "x-kode-test-noapp:1" // mailto: is another matter`,
		"hotel_test.go":    `address := "hotel:1"`,
		"detector_test.go": "profile := `(deny lsopen (with send-signal SIGKILL))`; address := \"mailto:a@b.invalid\"",
	})
	if want := []string{"page_test.go", "settings_test.go", "upper_test.go"}; !slices.Equal(got, want) {
		t.Fatalf("flagged %v, want %v", got, want)
	}
}
