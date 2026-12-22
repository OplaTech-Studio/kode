package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/OplaTech-Studio/kode/internal/config"
)

// maxHookScriptHashBytes bounds how much of one hook script is hashed; a
// larger file is identified by its size and the hash of its first bytes.
const maxHookScriptHashBytes = 16 << 20

// projectHookScripts returns the content digest of every file inside the
// worktree that a project hook command names (the program, or a script
// passed to an interpreter), so editing the script asks for trust again.
func (s *sharedFSState) projectHookScripts(hooks config.HooksConfig) []config.HookScriptDigest {
	var argvs [][]string
	for _, item := range hooks.PostEdit {
		argvs = append(argvs, item.Command)
	}
	for _, ev := range config.AllHookEvents {
		for _, item := range hooks.ForEvent(ev) {
			argvs = append(argvs, item.Command)
		}
	}
	seenArg, seenPath := map[string]bool{}, map[string]bool{}
	var out []config.HookScriptDigest
	for _, argv := range argvs {
		for _, arg := range argv {
			if arg == "" || arg == config.HookFilePlaceholder || seenArg[arg] {
				continue
			}
			seenArg[arg] = true
			if d, ok := s.hookScriptDigest(arg); ok && !seenPath[d.Path] {
				seenPath[d.Path] = true
				out = append(out, d)
			}
		}
	}
	return out
}

// hookScriptDigest hashes arg when it resolves (relative to the worktree,
// where hooks run) to a regular file inside the worktree.
func (s *sharedFSState) hookScriptDigest(arg string) (config.HookScriptDigest, bool) {
	if len(s.guards) == 0 || s.wsRoot == nil {
		return config.HookScriptDigest{}, false
	}
	loc, err := s.locate(arg)
	if err != nil || !loc.InWorktree {
		return config.HookScriptDigest{}, false
	}
	rel, ok := s.worktreeRel(loc.Abs)
	if !ok {
		return config.HookScriptDigest{}, false
	}
	f, err := s.wsRoot.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0) // a FIFO must not block
	if err != nil {
		return config.HookScriptDigest{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return config.HookScriptDigest{}, false
	}
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxHookScriptHashBytes)); err != nil {
		return config.HookScriptDigest{}, false
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if info.Size() > maxHookScriptHashBytes {
		sum = fmt.Sprintf("%s+%d", sum, info.Size())
	}
	return config.HookScriptDigest{Path: filepath.ToSlash(rel), SHA256: sum}, true
}
