package tools_test

import "testing"

func TestAFileThatIsNotThereIsToldInWords(t *testing.T) {
	t.Parallel()
	_, reg := newEdgeRegistry(t)
	out, err := reg.Execute(t.Context(), "read_file", mustJSON(t, map[string]any{"path": "missing.txt"}))
	if err != nil || !out.IsError || out.Content != "read_file missing.txt: there is no such file" {
		t.Errorf("read_file says %q, %v", out.Content, err)
	}
}
