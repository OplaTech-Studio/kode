package lsp

import (
	"context"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"

	"github.com/OplaTech-Studio/kode/internal/codeindex"
)

// watchedEventsPerFrame keeps the notification after a large checkout far
// below the frame limit.
const watchedEventsPerFrame = 1000

// File change types of workspace/didChangeWatchedFiles.
const (
	fileCreated = 1
	fileChanged = 2
	fileDeleted = 3
)

// languageFiles stamps the files whose content decides what lang's server
// reports: its sources and its project files.
func (m *Manager) languageFiles(ctx context.Context, lang string) (map[string]codeindex.FileStamp, error) {
	projectFiles := m.entry(lang).projectFiles
	return codeindex.SourceStamps(ctx, m.ws, m.wsRoot, func(slashRel string) bool {
		of, _, _ := m.classify(slashRel)
		return of == lang || slices.Contains(projectFiles, path.Base(slashRel))
	})
}

// syncDisk tells the server which files changed on disk since it last heard:
// a shell command, a formatter or a checkout changes files without edit_file,
// and a server that is not told answers from the old ones. The caller sends
// target itself. It returns a snapshot of the stamps the server now holds.
// ponytail: walks the tree for each request, about 20 us a file; watch it with
// FSEvents or inotify if trees of 100,000 files matter.
func (m *Manager) syncDisk(ctx context.Context, client *Client, lang, target string) (map[string]codeindex.FileStamp, error) {
	unlock, err := m.lockDoc(ctx, "files on disk for "+lang)
	if err != nil {
		return nil, err
	}
	defer unlock()
	now, err := m.languageFiles(ctx, lang)
	if err != nil {
		return nil, err
	}

	var events []map[string]any
	var openChanged []string
	note := func(rel string, change int) {
		uri := m.fileURI(rel)
		events = append(events, map[string]any{"uri": uri, "type": change})
		if uri != target && client.isOpen(uri) {
			openChanged = append(openChanged, rel)
		}
	}
	for rel, stamp := range now {
		if old, known := client.disk[rel]; !known {
			note(rel, fileCreated)
		} else if old != stamp {
			note(rel, fileChanged)
		}
	}
	for rel := range client.disk {
		if _, exists := now[rel]; !exists {
			note(rel, fileDeleted)
		}
	}
	if len(events) == 0 {
		return maps.Clone(now), nil
	}

	client.resendAll()
	for _, rel := range openChanged {
		if err := m.resyncOpen(ctx, client, rel); err != nil {
			return nil, err
		}
	}
	for part := range slices.Chunk(events, watchedEventsPerFrame) {
		if err := client.Notify(ctx, "workspace/didChangeWatchedFiles", map[string]any{"changes": part}); err != nil {
			return nil, err
		}
	}
	client.disk = now
	return maps.Clone(now), nil
}

// sameOnDisk fails when one of the files is no longer as it was when the server
// was synced for this request: what the server worked out would then land in
// the wrong places.
func (m *Manager) sameOnDisk(ctx context.Context, f openFile, rels []string) error {
	unlock, err := m.lockDoc(ctx, "files on disk for "+f.lang)
	if err != nil {
		return err
	}
	defer unlock()
	now, err := m.languageFiles(ctx, f.lang)
	if err != nil {
		return err
	}
	for _, rel := range rels {
		stamp, watched := now[rel]
		if !watched {
			return fmt.Errorf("the server wants to change %s, which kode does not watch: it is ignored by git or no source file of the language", rel)
		}
		if f.disk[rel] != stamp {
			return fmt.Errorf("%s changed meanwhile; try again", rel)
		}
	}
	return nil
}

// resyncOpen sends an open document as it is on disk now, or closes it when it
// is gone or no longer a text file kode sends.
func (m *Manager) resyncOpen(ctx context.Context, client *Client, slashRel string) error {
	uri := m.fileURI(slashRel)
	unlock, err := m.lockDoc(ctx, uri)
	if err != nil {
		return err
	}
	defer unlock()
	content, err := readTextViaRoot(m.wsRoot, filepath.FromSlash(slashRel), slashRel)
	if err != nil {
		return client.closeDocument(ctx, uri)
	}
	_, langID, _ := m.classify(slashRel)
	_, _, err = client.syncDocument(ctx, uri, langID, content)
	return err
}

func (m *Manager) fileURI(slashRel string) string {
	return FileURI(filepath.Join(m.ws.WorktreeRoot, filepath.FromSlash(slashRel)))
}
