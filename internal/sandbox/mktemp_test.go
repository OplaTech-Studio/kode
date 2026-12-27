package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// Sub-agents start commands at the same moment, also right after an update.
func TestMktempIsWrittenByManyAtOnce(t *testing.T) {
	t.Parallel()
	for range 20 {
		tmp := filepath.Join(t.TempDir(), "sandbox")
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				env, dir, err := withMktemp([]string{"HOME=/h", "PATH=/nowhere"}, tmp)
				if err != nil || !strings.HasPrefix(env[1], "PATH="+dir+":") {
					t.Errorf("%q, %v", env, err)
				}
			})
		}
		wg.Wait()
		files, err := os.ReadDir(filepath.Join(filepath.Dir(tmp), "bin"))
		if err != nil || len(files) != 2 || files[0].Name() != "mktemp" || files[1].Name() != "timeout" {
			t.Fatalf("there is %v, %v", files, err)
		}
	}
}
