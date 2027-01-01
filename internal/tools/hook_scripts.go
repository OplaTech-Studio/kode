package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"unicode"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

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
	return s.filesNamed(argvs)
}

// CommandFiles returns the content digest of every file inside the worktree that command names, so
// that a yes to the command does not hold for other files of the same names.
func (r *Registry) CommandFiles(command string) []config.HookScriptDigest {
	return r.fsState.filesNamed([][]string{{command}})
}

// filesNamed are the files that the arguments of some commands name, each once.
func (s *sharedFSState) filesNamed(argvs [][]string) []config.HookScriptDigest {
	seenArg, seenPath := map[string]bool{}, map[string]bool{}
	var out []config.HookScriptDigest
	for _, argv := range argvs {
		if len(argv) > 0 && filepath.Base(argv[0]) == "tee" {
			argv = argv[:1] // tee writes its arguments
		}
		for _, arg := range argv {
			for _, name := range hookScriptNames(arg) {
				if seenArg[name] {
					continue
				}
				seenArg[name] = true
				// Python runs a directory through its __main__.py.
				for _, file := range []string{name, name + "/__main__.py"} {
					if d, ok := s.hookScriptDigest(file); ok && !seenPath[d.Path] {
						seenPath[d.Path] = true
						out = append(out, d)
					}
				}
			}
		}
	}
	return out
}

// hookScriptNames lists what may name a file in one command argument: the
// argument itself and, reading it as a shell string, each of its words, also in
// nested strings. A word that names no script costs at most one more trust
// prompt. A file that changes on every run costs one each time and skips the
// hook when nobody can answer, so what the string writes is left out.
func hookScriptNames(arg string) []string {
	if arg == "" || arg == config.HookFilePlaceholder {
		return nil
	}
	names := pathForms(arg)
	for _, word := range shellWords(arg) {
		if len(word) < len(arg) { // a word of its own; ends the recursion
			names = append(names, hookScriptNames(word)...)
		}
	}
	return names
}

// shellWords returns the words of src read as a shell string, after quote
// removal and with variables and command substitutions left empty, without
// redirect targets and tee arguments. What is not shell, such as inline Python,
// is split at spaces, quotes and punctuation.
func shellWords(src string) []string {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(src), "")
	if err != nil {
		return looseWords(src)
	}
	unset := &expand.Config{
		Env:      expand.ListEnviron(),
		CmdSubst: func(io.Writer, *syntax.CmdSubst) error { return nil },
	}
	var words []string
	written := map[*syntax.Word]bool{}
	syntax.Walk(file, func(node syntax.Node) bool {
		switch n := node.(type) {
		case *syntax.Redirect:
			written[n.Word] = strings.Contains(n.Op.String(), ">")
		case *syntax.CallExpr:
			markTeeArgs(n, written)
		case *syntax.Word:
			if written[n] {
				break // a substitution inside it still runs
			}
			if text, err := expand.Literal(unset, n); err == nil {
				words = append(words, text)
			} else { // ${ROOT:?} has no value to give
				words = append(words, looseWords(src[n.Pos().Offset():n.End().Offset()])...)
			}
		}
		return true
	})
	return words
}

func markTeeArgs(call *syntax.CallExpr, written map[*syntax.Word]bool) {
	if len(call.Args) == 0 || path.Base(call.Args[0].Lit()) != "tee" {
		return
	}
	for _, w := range call.Args[1:] {
		written[w] = true
	}
}

func looseWords(src string) []string {
	return strings.FieldsFunc(src, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`=;&|()<>,", r)
	})
}

// pathForms lists the paths a word may name: as it is, as a value after "=" or
// ",", behind a short flag (-r./x.js) or a file: or @ prefix, and without a
// leading variable ($ROOT/x.sh, or the "/x.sh" left of it once expanded).
func pathForms(word string) []string {
	var forms []string
	parts := strings.FieldsFunc(word, func(r rune) bool { return r == '=' || r == ',' })
	for _, part := range append(parts, word) {
		if len(part) > 2 && part[0] == '-' && part[1] != '-' {
			part = part[2:]
		}
		trimmed := strings.TrimPrefix(strings.TrimPrefix(part, "@"), "file:")
		forms = append(forms, part, trimmed)
		if _, rest, ok := strings.Cut(trimmed, "/"); ok && (trimmed[0] == '$' || trimmed[0] == '/') {
			forms = append(forms, rest)
		}
	}
	return forms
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

// ShellCommandLine renders argv as one shell-quoted command line, so whoever
// reads it, a permission rule or the user, gets exactly the words that run: an
// argument holding shell syntax cannot pass for another command.
func ShellCommandLine(argv []string) (string, error) {
	quoted := make([]string, len(argv))
	for i, a := range argv {
		q, err := syntax.Quote(a, syntax.LangBash)
		if err != nil {
			return "", fmt.Errorf("argument %d cannot be shell-quoted: %w", i, err)
		}
		quoted[i] = q
	}
	return strings.Join(quoted, " "), nil
}

// DescribeCommand is ShellCommandLine for showing argv to the user.
func DescribeCommand(argv []string) string {
	line, err := ShellCommandLine(argv)
	if err != nil {
		return fmt.Sprintf("%q", argv) // it holds a NUL byte, so it cannot run either
	}
	return line
}

func describeAllProjectHooks(hooksCfg config.HooksConfig, scripts []config.HookScriptDigest) []string {
	var descriptions []string
	for _, item := range hooksCfg.PostEdit {
		label := strings.TrimSpace(item.Name)
		if label == "" && len(item.Command) > 0 {
			label = item.Command[0]
		}
		descriptions = append(descriptions, fmt.Sprintf("post_edit · %s (%s, timeout %s): %s",
			label, item.Glob, hookTimeout(item.Timeout, defaultHookTimeout), DescribeCommand(item.Command)))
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
				ev, label, matcher, hookTimeout(item.Timeout, defaultLifecycleTimeout), DescribeCommand(item.Command)))
		}
	}
	for _, sc := range scripts {
		descriptions = append(descriptions, fmt.Sprintf("script %s (sha256 %s)", sc.Path, sc.SHA256[:min(12, len(sc.SHA256))]))
	}
	descriptions = append(descriptions, "not covered: files these commands reach in other ways (scripts a script or an @ argument file names, make targets, python -m, glob patterns, a directory's index.js, paths after a cd)")
	return descriptions
}
