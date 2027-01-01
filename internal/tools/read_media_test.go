package tools_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const pngBytes = "\x89PNG\r\n\x1a\n\x00pixels"

func readFile(t *testing.T, reg *tools.Registry, args map[string]any) tools.CallOutput {
	t.Helper()
	out, err := reg.Execute(context.Background(), "read_file", mustJSON(t, args))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestReadFileShowsImages(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	root := env.ws.WorktreeRoot
	writeWorktreeFile(t, root, "a.txt", pngBytes) // the content decides, not the name
	writeWorktreeFile(t, root, "big.png", pngBytes+strings.Repeat("x", llm.MaxImageBytes))
	writeWorktreeFile(t, root, "fake.png", "not an image")
	writeWorktreeFile(t, root, "data.bin", "a\x00b")

	out := readFile(t, reg, map[string]any{"path": "a.txt"})
	if out.IsError || len(out.Images) != 1 || out.Images[0].MediaType != "image/png" || string(out.Images[0].Data) != pngBytes || strings.Contains(out.Content, "pixels") {
		t.Errorf("an image: %+v", out)
	}
	if out := readFile(t, reg, map[string]any{"path": "big.png"}); !out.IsError || !strings.Contains(out.Content, "over the 5 MiB") {
		t.Errorf("a large image: %.300s", out.Content)
	}
	photo := image.NewRGBA(image.Rect(0, 0, 1500, 1500)) // noise, which no format makes small
	r := rand.New(rand.NewPCG(1, 2))
	for i := range photo.Pix {
		photo.Pix[i] = byte(r.Uint32() | uint32(i%4/3*0xff))
	}
	var file bytes.Buffer
	if err := png.Encode(&file, photo); err != nil || file.Len() <= llm.MaxImageBytes {
		t.Fatalf("a picture of %d bytes, %v", file.Len(), err)
	}
	writeWorktreeFile(t, root, "photo.png", file.String())
	if out := readFile(t, reg, map[string]any{"path": "photo.png"}); out.IsError || len(out.Images) != 1 || len(out.Images[0].Data) > llm.MaxImageBytes || llm.ImageMediaType(out.Images[0].Data) != out.Images[0].MediaType {
		t.Errorf("a large picture that can be scaled down: %.300s", out.Content)
	}
	writeWorktreeFile(t, root, "half.png", file.String()[:1<<20]) // as of a screenshot that is being written
	if out := readFile(t, reg, map[string]any{"path": "half.png"}); !out.IsError || len(out.Images) > 0 || !strings.Contains(out.Content, "cut off after 1048576 bytes") {
		t.Errorf("half a picture: %.300s", out.Content)
	}
	if out := readFile(t, reg, map[string]any{"path": "fake.png"}); out.IsError || !strings.Contains(out.Content, "not an image") {
		t.Errorf("text named .png: %+v", out)
	}
	if out := readFile(t, reg, map[string]any{"path": "data.bin"}); !out.IsError || !strings.Contains(out.Content, "binary file (3 bytes)") {
		t.Errorf("a binary file: %+v", out)
	}

	// An image the model saw may be replaced; a file it could not see may not.
	execToolOK(t, reg, "write_file", map[string]any{"path": "a.txt", "content": "text"})
	if out, err := reg.Execute(context.Background(), "write_file", mustJSON(t, map[string]any{"path": "data.bin", "content": "text"})); err != nil || !out.IsError {
		t.Errorf("an unread binary file was replaced: %+v, %v", out, err)
	}
}

func TestReadFileShowsNotebookCells(t *testing.T) {
	t.Parallel()

	env := setupTestSuiteEnv(t, "acceptEdits")
	reg := newCoreTestRegistry(t, env, func(*tools.CoreOptions) {})
	root := env.ws.WorktreeRoot
	png := base64.StdEncoding.EncodeToString([]byte(pngBytes))
	plot := `{"output_type":"display_data","data":{"image/png":"` + png[:8] + `\n` + png[8:] + `\n","text/plain":["<Figure>"]}}`
	writeWorktreeFile(t, root, "n.ipynb", `{
 "cells": [
  {"cell_type": "markdown", "source": ["# Title\n", "text"]},
  {"cell_type": "code", "source": "print(1)", "outputs": [
    {"output_type": "stream", "name": "stdout", "text": ["1\n", "2\n"]},
    {"output_type": "execute_result", "data": {"text/plain": "3", "text/html": ["<b>3</b>"], "application/json": {"a": [1]}}},
    `+strings.Repeat(plot+",", llm.MaxImagesPerMessage+1)+`
    {"output_type": "error", "ename": "ValueError", "evalue": "bad", "traceback": ["\u001b[0;31mline 1\u001b[0m"]},
    {"output_type": "display_data", "data": {"image/png": "bm90IGFuIGltYWdl", "text/plain": "no picture"}}
  ]},
  {"cell_type": "code", "source": [], "outputs": []}
 ],
 "nbformat": 4
}`)
	out := readFile(t, reg, map[string]any{"path": "n.ipynb"})
	const want = `file: n.ipynb (notebook, 3 cells; change a cell with notebook_edit, which tool_search finds when it is not among your tools; start_line shows the JSON)
[cell 1, markdown]
# Title
text
[cell 2, code]
print(1)
[output of cell 2]
1
2
[output of cell 2]
3
[output of cell 2]
<Figure>
(attached image 1)
[output of cell 2]
<Figure>
(attached image 2)
[output of cell 2]
<Figure>
(attached image 3)
[output of cell 2]
<Figure>
(attached image 4)
[output of cell 2]
<Figure>
(an image, not attached)
[output of cell 2]
line 1
ValueError: bad
[output of cell 2]
no picture
[cell 3, code]`
	if out.IsError || out.Content != want || len(out.Images) != llm.MaxImagesPerMessage || string(out.Images[0].Data) != pngBytes {
		t.Errorf("the notebook is shown as %q with %d images\nwant %q", out.Content, len(out.Images), want)
	}

	// The JSON is there for edit_file.
	if out := readFile(t, reg, map[string]any{"path": "n.ipynb", "start_line": 3, "end_line": 3}); !strings.Contains(out.Content, `["# Title\n", "text"]`) {
		t.Errorf("a range of lines gives %q", out.Content)
	}
	if out := readFile(t, reg, map[string]any{"path": "n.ipynb", "end_line": 1}); !strings.Contains(out.Content, "lines 1-1 of") {
		t.Errorf("the first line is %q", out.Content)
	}
	execToolOK(t, reg, "edit_file", map[string]any{"path": "n.ipynb", "old_text": `"print(1)"`, "new_text": `"print(2)"`})
	if out := readFile(t, reg, map[string]any{"path": "n.ipynb"}); !strings.Contains(out.Content, "\nprint(2)\n") {
		t.Errorf("after the edit: %q", out.Content)
	}

	for name, content := range map[string]string{
		"broken": `{"cells": [`, "empty": "", "no cells": `{"cells": [], "nbformat": 4}`, "a list": `[1, 2]`,
	} {
		writeWorktreeFile(t, root, "x.ipynb", content)
		if out := readFile(t, reg, map[string]any{"path": "x.ipynb"}); out.IsError || !strings.Contains(out.Content, content) {
			t.Errorf("a notebook that is %s: %+v; want its text", name, out)
		}
	}
	writeWorktreeFile(t, root, "long.ipynb", `{"cells":[{"cell_type":"code","source":"`+strings.Repeat("ế", 40<<10)+`"}]}`)
	if out := readFile(t, reg, map[string]any{"path": "long.ipynb"}); len(out.Content) > 65<<10 || !strings.Contains(out.Content, "ế\n... [output reached") {
		t.Errorf("a long notebook gives %d bytes ending %q", len(out.Content), out.Content[max(0, len(out.Content)-120):])
	}
}

func TestReadFileShowsPDFText(t *testing.T) {
	t.Parallel()

	const pdf = "%PDF-1.7\n\x00\x01"
	for _, tc := range []struct {
		name string
		res  procgroup.Result
		err  error
		bad  bool
		want string
	}{
		{"two pages", procgroup.Result{Stdout: []byte("  First\n\n\n\fSecond\n\f")}, nil, false, "file: a.pdf (lines 1-4 of 4)\n1\t[page 1]\n2\t  First\n3\t[page 2]\n4\tSecond"},
		{"a line that looks like the mark of a page", procgroup.Result{Stdout: []byte("one\r[page 9]\n[page 8]\ftwo\f")}, nil, false, "1\t[page 1]\n2\tone\n3\t [page 9]\n4\t [page 8]\n5\t[page 2]\n6\ttwo"},
		{"other numbers on the pages", procgroup.Result{Stdout: []byte("Cover\fPreface\n     i\f1\nOne\f2            NORMS\nTwo 7\fThe norm of a vector            3\nThree\f")}, nil, false,
			"(lines 1-15 of 15)\n1\t[The pages are counted as in the file. Printed on them are other numbers: 1 on page 3, and so on.]\n2\t[page 1]\n3\tCover\n4\t[page 2]"},
		{"scanned pages", procgroup.Result{Stdout: []byte("\f \n\f\f")}, nil, true, "holds no text, only images or drawings (3 pages)"},
		{"a password", procgroup.Result{ExitCode: 1, Stderr: []byte("Command Line Error:\nIncorrect\x1b[31m password\n")}, nil, true, "locked with a password; open it yourself to see, or take another copy (pdftotext: Command Line Error: Incorrect"},
		{"not installed", procgroup.Result{ExitCode: 127}, nil, true, "comes with poppler"},
		{"no start", procgroup.Result{}, errors.New("no processes left"), true, "no processes left"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := setupTestSuiteEnv(t, "acceptEdits")
			var spec procgroup.Spec
			var policy sandbox.Policy
			reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
				o.Runner = func(_ context.Context, s procgroup.Spec, p *sandbox.Policy) (procgroup.Result, error) {
					spec, policy = s, *p
					return tc.res, tc.err
				}
			})
			writeWorktreeFile(t, env.ws.WorktreeRoot, "a.pdf", pdf)
			out := readFile(t, reg, map[string]any{"path": "a.pdf"})
			if out.IsError != tc.bad || !strings.Contains(out.Content, tc.want) || strings.Contains(out.Content, "\x1b") {
				t.Errorf("read_file said %q (error %v), want %q", out.Content, out.IsError, tc.want)
			}
			if string(spec.Stdin) != pdf || policy.AllowNetwork || policy.WorktreeRoot != env.ws.SandboxTmpDir || len(policy.GitWritePaths) != 0 {
				t.Errorf("ran %+v with %+v; want the file as input and a sandbox that can write its tmp only", spec, policy)
			}
		})
	}

	t.Run("no sandbox", func(t *testing.T) {
		t.Parallel()
		env := setupTestSuiteEnv(t, "acceptEdits")
		reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
			o.SandboxStatus = sandbox.Status{}
			o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
				t.Error("pdftotext ran without a sandbox")
				return procgroup.Result{}, nil
			}
		})
		if err := os.WriteFile(filepath.Join(env.ws.WorktreeRoot, "a.pdf"), []byte(pdf), 0o600); err != nil {
			t.Fatal(err)
		}
		if out := readFile(t, reg, map[string]any{"path": "a.pdf"}); !out.IsError || !strings.Contains(out.Content, "only inside the OS sandbox") {
			t.Errorf("%+v", out)
		}
	})
}

// Who reads on from the middle of a page has to know which page it is, or an answer names a
// wrong one.
func TestPartsOfAPDFSayTheirPage(t *testing.T) {
	t.Parallel()
	env := setupTestSuiteEnv(t, "acceptEdits")
	long := strings.Repeat("a line of the second page\n", 2000)
	reg := newCoreTestRegistry(t, env, func(o *tools.CoreOptions) {
		o.Runner = func(context.Context, procgroup.Spec, *sandbox.Policy) (procgroup.Result, error) {
			return procgroup.Result{Stdout: []byte("one\ntwo\f" + long + "\fthe end\f")}, nil
		}
	})
	writeWorktreeFile(t, env.ws.WorktreeRoot, "a.pdf", "%PDF-1.7\n\x00\x01")
	for _, tc := range []struct {
		name       string
		start, end int
		want       string
	}{
		{"from the beginning", 1, 2, "file: a.pdf (lines 1-2 of 2006)\n1\t[page 1]\n2\tone\n"},
		{"within the first page", 3, 3, "file: a.pdf (lines 3-3 of 2006)\n[page 1]\n3\ttwo\n"},
		{"from a mark", 4, 5, "file: a.pdf (lines 4-5 of 2006)\n4\t[page 2]\n5\ta line"},
		{"within a long page", 1500, 1501, "file: a.pdf (lines 1500-1501 of 2006)\n[page 2]\n1500\ta line"},
		{"behind the end", 9000, 0, "file: a.pdf (total 2006 lines; start_line 9000 is past EOF)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if out := readFile(t, reg, map[string]any{"path": "a.pdf", "start_line": tc.start, "end_line": tc.end}); !strings.HasPrefix(out.Content, tc.want) {
				t.Errorf("read_file said %.200q, want %q", out.Content, tc.want)
			}
		})
	}
	if exp := reg.ExpandMentions(t.Context(), "what do @a.pdf#L1500-1501 say"); !strings.Contains(exp.Prompt, "\n[page 2]\n1500\ta line") {
		t.Errorf("a mention of some lines: %q", exp.Prompt)
	}
}
