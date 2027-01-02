package tools

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/procgroup"
	"github.com/OplaTech-Studio/kode/internal/sandbox"
	"github.com/OplaTech-Studio/kode/internal/textutil"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

const pdfTimeout = 30 * time.Second

// showFile turns a file into what the model gets: numbered lines, an image,
// the text of a PDF, or the cells of a notebook. A range of lines asks for the
// notebook's own JSON. whole says that the model gets all of the file.
func (s *sharedFSState) showFile(ctx context.Context, path string, data []byte, args readFileArgs) (out CallOutput, whole bool) {
	refuse := func(why string) (CallOutput, bool) {
		return CallOutput{Content: fmt.Sprintf("read_file %s: %s", path, why), IsError: true}, false
	}
	content := string(data)
	switch mt := llm.ImageMediaType(data); {
	case mt != "":
		img := llm.Image{MediaType: mt, Data: data}
		if img.CutOff() {
			return refuse(fmt.Sprintf("the image is cut off after %d bytes; it is damaged, or still being written", len(data)))
		}
		if len(data) > llm.MaxImageBytes {
			img = img.Light()
		}
		if len(img.Data) > llm.MaxImageBytes {
			return refuse(fmt.Sprintf("%d bytes is over the %d MiB of an image, and kode cannot scale it down", len(data), llm.MaxImageBytes>>20))
		}
		return CallOutput{
			Content: fmt.Sprintf("file: %s (%s, %d bytes), attached as an image", path, mt, len(data)),
			Images:  []llm.Image{img},
			Summary: "1 image",
		}, true
	case bytes.HasPrefix(data, pdfMagic):
		text, err := s.pdfText(ctx, data)
		if err != nil {
			return refuse(err.Error())
		}
		content = text
	case strings.EqualFold(filepath.Ext(path), ".ipynb") && args.StartLine <= 0 && args.EndLine <= 0:
		if out, whole, ok := showNotebook(path, data); ok {
			return out, whole
		}
	}
	if holdsNUL(content) {
		return refuse(unreadable(data, int64(len(data))))
	}
	formatted, summary, whole := formatNumberedSlice(path, content, args.StartLine, args.EndLine)
	if bytes.HasPrefix(data, pdfMagic) || strings.HasPrefix(filepath.Base(path), "web_fetch-") { // or a log of web_fetch
		formatted = underItsPage(formatted, content, args.StartLine)
	}
	if inOtherEncoding(content) {
		formatted += otherEncodingNote
	}
	return CallOutput{Content: formatted, Summary: summary}, whole
}

// pdfMagic is how a PDF begins.
var pdfMagic = []byte("%PDF-")

// pdfText extracts text with pdftotext of poppler. A PDF is untrusted input to
// a large parser, so it runs only in the sandbox, without network, and may
// write nothing but its temporary directory.
func (s *sharedFSState) pdfText(ctx context.Context, data []byte) (string, error) {
	if !s.sandboxStatus.Available {
		return "", fmt.Errorf("a PDF is read only inside the OS sandbox, which is not available here")
	}
	runCtx, cancel := context.WithTimeout(ctx, pdfTimeout)
	defer cancel()
	policy := sandbox.DefaultPolicy(s.ws, false)
	policy.WorktreeRoot, policy.GitWritePaths, policy.GitIndexDir = policy.ProjectTmpDir, nil, ""
	res, err := s.runner(runCtx, procgroup.Spec{
		Path:  "pdftotext",
		Args:  []string{"-layout", "-enc", "UTF-8", "-", "-"},
		Dir:   s.ws.SandboxTmpDir,
		Env:   withChildTmpDir(config.MinimalChildEnv(), s.ws.SandboxTmpDir),
		Stdin: data,
	}, &policy)
	switch {
	case ctx.Err() != nil:
		return "", ctx.Err()
	case err != nil:
		return "", fmt.Errorf("pdftotext: %w", err)
	case res.ExitCode == 127:
		return "", fmt.Errorf("reading a PDF needs pdftotext, which is not installed (it comes with poppler)")
	case res.ExitCode != 0:
		return "", fmt.Errorf("this PDF cannot be read: it may be damaged, cut off or locked with a password; open it yourself to see, or take another copy (pdftotext: %s)", ui.ClipOneLine(string(res.Stderr), 200))
	}
	text := strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(string(res.Stdout))
	pages := strings.Split(strings.TrimSuffix(text, "\f"), "\f")
	if strings.TrimSpace(strings.Join(pages, "")) == "" {
		return "", fmt.Errorf("the PDF holds no text, only images or drawings (%d %s)", len(pages), textutil.Plural(len(pages), "page", "pages"))
	}
	var b strings.Builder
	if at, printed := printedNumber(pages); printed > 0 {
		_, _ = fmt.Fprintf(&b, "[The pages are counted as in the file. Printed on them are other numbers: %d on page %d, and so on.]\n", printed, at)
	}
	for i, page := range pages {
		page = strings.ReplaceAll("\n"+strings.TrimRight(page, " \n"), "\n[page ", "\n [page ") // only kode marks a page
		_, _ = fmt.Fprintf(&b, "[page %d]%s\n", i+1, page)
	}
	return b.String(), nil
}

// pageMark is the line above each page in the text of a PDF.
var pageMark = textutil.Lazily(`^\[page \d+\]$`)

// pageBefore is the mark of the page that lines[at] is on, or "" when that line is a mark or has
// none before it.
func pageBefore(lines []string, at int) string {
	for i := min(at, len(lines)-1); i >= 0; i-- {
		if pageMark.Get().MatchString(lines[i]) {
			if i == at {
				return ""
			}
			return lines[i]
		}
	}
	return ""
}

// underItsPage puts the mark of its page above numbered lines of text that begin at line first,
// within a page: who reads on from there has to know which one it is.
func underItsPage(numbered, text string, first int) string {
	page := pageBefore(strings.Split(text, "\n"), first-1)
	head, lines, ok := strings.Cut(numbered, "\n")
	if page == "" || !ok {
		return numbered
	}
	return head + "\n" + page + "\n" + lines
}

// edgeNumber is a number that stands at an end of a line, far from the rest of it, as that of a
// page does in the first or the last one. A heading such as "3  Results" is nearer to its number.
var edgeNumber = textutil.Lazily(`^(\d{1,4})(?:\s{8,}|$)|\s{8,}(\d{1,4})$`)

// printedNumber returns a page and the number that is printed on it, when the printed numbers
// differ from those of the file, and 0 when they do not or cannot be known: at least three pages
// and half of all have to be apart by the same, and no three others by something else.
func printedNumber(pages []string) (at, printed int) {
	apart := map[int][]int{} // the pages for each difference
	for i, page := range pages {
		lines := strings.Split(strings.TrimSpace(page), "\n")
		found := map[int]bool{}
		for _, line := range []string{lines[0], lines[len(lines)-1]} {
			for _, m := range edgeNumber.Get().FindAllStringSubmatch(strings.TrimSpace(line), -1) {
				if n, err := strconv.Atoi(m[1] + m[2]); err == nil && n > 0 && !found[n] {
					found[n] = true
					apart[n-i-1] = append(apart[n-i-1], i+1)
				}
			}
		}
	}
	for by, on := range apart {
		switch {
		case len(on) < 3:
		case at > 0 || by == 0 || 2*len(on) < len(pages):
			return 0, 0
		default:
			at, printed = on[0], on[0]+by
		}
	}
	return at, printed
}

// notebookText is text that a notebook stores as one string or as lines.
type notebookText string

func (t *notebookText) UnmarshalJSON(raw []byte) error {
	var lines []string
	if json.Unmarshal(raw, &lines) == nil {
		*t = notebookText(strings.Join(lines, ""))
		return nil
	}
	var one string
	if json.Unmarshal(raw, &one) == nil { // another shape is a widget's data
		*t = notebookText(one)
	}
	return nil
}

type notebook struct {
	Cells []struct {
		ID      notebookText `json:"id"`
		Type    string       `json:"cell_type"`
		Source  notebookText `json:"source"`
		Outputs []struct {
			Text      notebookText            `json:"text"`
			Data      map[string]notebookText `json:"data"`
			ErrorName string                  `json:"ename"`
			Error     string                  `json:"evalue"`
			Traceback []string                `json:"traceback"`
		} `json:"outputs"`
	} `json:"cells"`
}

// validCellID reports whether the notebook format allows id.
func validCellID(id string) bool {
	return id != "" && len(id) <= 64 && strings.Trim(id, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_") == ""
}

// decodeNotebook reads a notebook. An id that is not valid, or that several cells have,
// names no cell and is left out.
func decodeNotebook(data []byte) (nb notebook, err error) {
	if err := json.Unmarshal(data, &nb); err != nil {
		return nb, err
	}
	uses := map[notebookText]int{}
	for _, c := range nb.Cells {
		uses[c.ID]++
	}
	for i, c := range nb.Cells {
		if uses[c.ID] > 1 || !validCellID(string(c.ID)) {
			nb.Cells[i].ID = ""
		}
	}
	return nb, nil
}

// cellsOfBoth is what a person reads of a notebook that is written in place of another one:
// the cells, as its JSON tells nobody anything. What they do not show is shown as it stands
// in the file.
func cellsOfBoth(was, is string) (before, after string) {
	before, known := cellsAsText(was)
	after, ok := cellsAsText(is)
	if !ok || !known && was != "" || before == after {
		return was, is
	}
	return before, after
}

func cellsAsText(text string) (_ string, ok bool) {
	nb, err := decodeNotebook([]byte(text))
	if err != nil || nb.Cells == nil {
		return "", false
	}
	var parts []string
	part := func(head, text string) {
		parts = append(parts, "["+head+"]\n"+strings.TrimRight(text, "\n")+"\n")
	}
	for i, c := range nb.Cells {
		part(fmt.Sprintf("cell %d, %s", i+1, c.Type), string(c.Source))
		for _, o := range c.Outputs {
			shown := string(o.Text + o.Data["text/plain"])
			if o.ErrorName != "" {
				shown += o.ErrorName + ": " + o.Error
			}
			for _, kind := range slices.Sorted(maps.Keys(o.Data)) {
				if kind != "text/plain" {
					shown += fmt.Sprintf("\n(%s, %d bytes)", kind, len(o.Data[kind]))
				}
			}
			part(fmt.Sprintf("output of cell %d", i+1), strings.TrimLeft(shown, "\n"))
		}
	}
	return strings.Join(parts, "\n"), true
}

var colorCodes = regexp.MustCompile("\x1b\\[[0-9;]*m")

// showNotebook lists the cells of a Jupyter notebook with their outputs, and
// attaches its first pictures, whole when all of them fit. ok is false when data is no
// notebook with cells.
// It names notebook_edit, which the model may have to look up: nothing else does.
func showNotebook(path string, data []byte) (out CallOutput, whole, ok bool) {
	nb, err := decodeNotebook(data)
	if err != nil || nb.Cells == nil {
		return out, false, false
	}
	var b strings.Builder
	_, _ = fmt.Fprintf(&b, "file: %s (notebook, %d %s; change a cell with "+notebookEditName+", which tool_search finds when it is not among your tools; start_line shows the JSON)\n", path, len(nb.Cells), textutil.Plural(len(nb.Cells), "cell", "cells"))
	section := func(head, text string) {
		_, _ = fmt.Fprintf(&b, "[%s]\n%s\n", head, strings.TrimRight(text, "\n"))
	}
	for i, cell := range nb.Cells {
		head := fmt.Sprintf("cell %d, %s", i+1, cell.Type)
		if cell.ID != "" {
			head += ", id " + string(cell.ID)
		}
		section(head, string(cell.Source))
		for _, o := range cell.Outputs {
			text := string(o.Text + o.Data["text/plain"])
			if o.ErrorName != "" {
				text = colorCodes.ReplaceAllString(strings.Join(append(o.Traceback, o.ErrorName+": "+o.Error), "\n"), "")
			}
			for _, mt := range []string{"image/png", "image/jpeg"} {
				img, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(string(o.Data[mt]), "\n", ""))
				if err != nil || len(img) == 0 || len(img) > llm.MaxImageBytes || llm.ImageMediaType(img) != mt {
					continue
				}
				if len(out.Images) == llm.MaxImagesPerMessage {
					text += "\n(an image, not attached)"
					continue
				}
				out.Images = append(out.Images, llm.Image{MediaType: mt, Data: img})
				text += fmt.Sprintf("\n(attached image %d)", len(out.Images))
			}
			if text = strings.TrimLeft(text, "\n"); text != "" {
				section(fmt.Sprintf("output of cell %d", i+1), text)
			}
		}
	}
	if len(nb.Cells) == 0 {
		b.Write(data)
	}
	out.Content = strings.TrimRight(b.String(), "\n")
	if whole = len(out.Content) <= maxReadOutputBytes; !whole {
		out.Content = textutil.TruncateUTF8(out.Content, maxReadOutputBytes) +
			fmt.Sprintf("\n... [output reached the %d KiB read budget; read the JSON with start_line for the rest]", maxReadOutputBytes>>10)
	}
	out.Summary = fmt.Sprintf("%d %s", len(nb.Cells), textutil.Plural(len(nb.Cells), "cell", "cells"))
	return out, whole, true
}
