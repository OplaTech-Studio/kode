package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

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
			for _, name := range hookScriptNames(arg) {
				if seenArg[name] {
					continue
				}
				seenArg[name] = true
				if d, ok := s.hookScriptDigest(name); ok && !seenPath[d.Path] {
					seenPath[d.Path] = true
					out = append(out, d)
				}
			}
		}
	}
	return out
}

// hookScriptNames lists what may name a file in one command argument: the
// argument itself and the words of a shell string or of --flag=value. A word
// that starts with a variable or a command substitution ($PWD/x.sh, or the
// "/x.sh" left of "$(pwd)/x.sh") also counts without its first component. A
// word that names no script costs at most one more trust prompt.
func hookScriptNames(arg string) []string {
	if arg == "" || arg == config.HookFilePlaceholder {
		return nil
	}
	names := []string{arg}
	for _, word := range strings.FieldsFunc(arg, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`=;&|()<>,", r)
	}) {
		names = append(names, word)
		if _, rest, ok := strings.Cut(word, "/"); ok && (word[0] == '$' || word[0] == '/') {
			names = append(names, rest)
		}
	}
	return names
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

func describeAllProjectHooks(hooksCfg config.HooksConfig, scripts []config.HookScriptDigest) []string {
	var descriptions []string
	for _, item := range hooksCfg.PostEdit {
		label := strings.TrimSpace(item.Name)
		if label == "" && len(item.Command) > 0 {
			label = item.Command[0]
		}
		descriptions = append(descriptions, fmt.Sprintf("post_edit · %s (%s, timeout %s): %s",
			label, item.Glob, hookTimeout(item.Timeout, defaultHookTimeout), strings.Join(item.Command, " ")))
	}
	for _, ev := range config.AllHookEvents {
		for _, item := range hooksCfg.ForEvent(ev) {
			label := strings.TrimSpace(item.Name)
			if label == "" && len(item.Command) > 0 {
				label = filepath.Base(item.Command[0])
			}
			matcher := item.Matcher
			if matcher == "" {
				matcher = "*"
			}
			descriptions = append(descriptions, fmt.Sprintf("%s · %s (%s, timeout %s): %s",
				ev, label, matcher, hookTimeout(item.Timeout, defaultLifecycleTimeout), strings.Join(item.Command, " ")))
		}
	}
	for _, sc := range scripts {
		descriptions = append(descriptions, fmt.Sprintf("script %s (sha256 %s)", sc.Path, sc.SHA256[:min(12, len(sc.SHA256))]))
	}
	descriptions = append(descriptions, "not covered: files these commands reach in other ways (scripts a script calls, make targets, python -m, paths after a cd)")
	return descriptions
}
