package slash

import (
	"fmt"
	"slices"
	"sync"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/config"
)

func TestModelListsUseSerializesConcurrentWrites(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	const n = 20
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := &modelLists{dir: dir}
			l.use(config.ModelSpec{Provider: "default", Model: fmt.Sprintf("m-%d", i)})
		}(i)
	}
	wg.Wait()

	got := (&modelLists{dir: dir}).used()
	for i := range n {
		want := fmt.Sprintf("default/m-%d", i)
		if !slices.Contains(got, want) {
			t.Errorf("lost concurrent recent model %s; got %d entries", want, len(got))
		}
	}
}
