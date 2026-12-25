package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/OplaTech-Studio/kode/internal/llm"
	"github.com/OplaTech-Studio/kode/internal/ui"
)

// SavePicture writes a PNG that the tool op has made to the file at path, by the
// rules of write_file: a picture belongs to a page or a report that is written.
// It replaces only what is a picture already.
func (r *Registry) SavePicture(ctx context.Context, op, path string, png []byte) (CallOutput, error) {
	s := r.fsState
	ac := AgentFromContext(ctx, s.defaultAuth, s.defaultTracker)
	refuse := func(why string) *CallOutput {
		return &CallOutput{Content: fmt.Sprintf("%s %s: %s", op, path, why), IsError: true}
	}
	if !strings.EqualFold(filepath.Ext(path), ".png") {
		return *refuse("the name of the file has to end in .png"), nil
	}
	target, denied := s.resolveChange(ctx, ac, path)
	if denied != nil {
		return *denied, nil
	}
	if target.ask {
		denied, err := s.promptEditApproval(ctx, ac, ui.EditPrompt{Operation: op, Path: target.relPath, NewContent: fmt.Sprintf("(a picture of %d KB)", (len(png)+1023)/1024)})
		if err != nil {
			return CallOutput{}, err
		}
		if denied != nil {
			return *denied, nil
		}
	}
	res, err := s.writeLocked(ctx, ac, op, target.relPath, target.trackerKey, func(disk []byte, perm os.FileMode, exists bool) (string, os.FileMode, *CallOutput) {
		if exists && llm.ImageMediaType(disk) == "" {
			return "", 0, refuse("there is a file already, which is no picture")
		}
		return string(png), perm, nil
	})
	if err != nil {
		return CallOutput{}, err
	}
	if res.failed != nil {
		return *res.failed, nil
	}
	return CallOutput{Content: "saved as " + filepath.ToSlash(target.relPath)}, nil
}
