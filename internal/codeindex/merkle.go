// Package codeindex implements worktree-scoped per-file SHA-256 change detection
// with a stat shortcut, native Tree-sitter AST symbol outlining and chunking,
// SQLite FTS5 + vector persistence, and Hybrid Reciprocal Rank Fusion (RRF) search.
package codeindex

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/tools"
)

const (
	defaultMaxIndexedFileBytes = 1 << 20 // 1 MiB per source file
	defaultMaxIndexedFiles     = 25_000
	maxGitignoreBytes          = 256 * 1024
	binaryCheckBytes           = 8192
)

// ScannedFile holds the stat and content SHA-256 of one regular workspace file.
type ScannedFile struct {
	RelPath   string
	SHA256    string
	Language  string
	LineCount int
	ByteSize  int
	// ModTimeNs and Inode let the next sync skip the file while its stat is
	// unchanged. A ModTimeNs of 0 forces a re-read.
	ModTimeNs int64
	Inode     uint64
}

// fileStat is what a sync compares to decide whether a file must be re-read.
type fileStat struct {
	size      int64
	modTimeNs int64
	inode     uint64
}

func statOf(info fs.FileInfo) fileStat {
	st := fileStat{size: info.Size(), modTimeNs: info.ModTime().UnixNano()}
	if sys, ok := info.Sys().(*syscall.Stat_t); ok {
		st.inode = uint64(sys.Ino) //nolint:unconvert // Ino is uint32 on some platforms
	}
	return st
}

// candidateFile is a file the walk will index, with its current stat.
type candidateFile struct {
	rel  string
	stat fileStat
}

// secretFilePatterns name files that hold credentials. They are never indexed,
// so their content is never embedded, uploaded or returned by a search, even
// when a repository forgets to ignore them. Patterns match the lower-cased base
// name. The list is a superset of kode server's, which rejects these names too.
var secretFilePatterns = []string{
	".env*", // .env, .env.local, .envrc, .env-sample, .environment
	"credentials", "credentials.*",
	"*.pem", "*.key", "*.p12", "*.pfx", "*.p8", "*.jks", "*.keystore", "*.kdbx",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*",
	"*.tfstate*", "*.tfvars*",
	".pgpass", ".htpasswd", ".netrc", ".npmrc", ".pypirc", ".git-credentials",
	"kubeconfig", "kubeconfig.*", "*.kubeconfig",
	"secrets", "secrets.*", "*.secret", "*.secrets",
}

// credentialCodeExts are source extensions both kode and kode server treat as
// code, so a name such as aws_credentials.go stays indexed. Any other file with
// "credentials" in its name (aws_credentials.json, db_credentials.java) is a secret.
var credentialCodeExts = map[string]bool{
	".go": true, ".py": true, ".ts": true, ".tsx": true, ".js": true, ".jsx": true,
	".rs": true, ".sh": true, ".bash": true, ".zsh": true,
}

// isSecretFile reports whether name is a credential file. SSH keys are id_<type>
// with no extension, so id_custom is skipped while source files such as
// id_utils.go are kept.
func isSecretFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasPrefix(lower, "id_") && !strings.Contains(lower, ".") {
		return true
	}
	for _, p := range secretFilePatterns {
		if ok, _ := path.Match(p, lower); ok {
			return true
		}
	}
	return strings.Contains(lower, "credentials") && !credentialCodeExts[path.Ext(lower)]
}

// unprintablePath reports paths with control, format (bidi) or other
// non-printing characters. Such a name could fake lines or reorder text in
// search output, so the file is not indexed.
func unprintablePath(p string) bool {
	return strings.ContainsFunc(p, func(r rune) bool { return !unicode.IsPrint(r) })
}

// neverIndexed reports entries the walk leaves out whatever the ignore rules
// say: git metadata, sub-agent worktrees, unprintable names, secret files,
// paths the read rules deny and symlinks. A link is never followed: a target
// worth indexing is walked under its own name, where the secret, deny and
// ignore rules see what it is.
func neverIndexed(slashPath string, d fs.DirEntry, denied func(slashRel string) bool) bool {
	name := d.Name()
	return d.Type()&fs.ModeSymlink != 0 ||
		strings.EqualFold(name, ".git") || strings.EqualFold(slashPath, tools.WorktreesDir) ||
		unprintablePath(name) || (!d.IsDir() && isSecretFile(name)) || denied(slashPath)
}

// walkCandidates walks root and returns the files to index, sorted by path.
// baseRules (git's exclude files) apply below every .gitignore. When more than
// maxFiles files qualify, the walk stops and truncatedAt is maxFiles.
func walkCandidates(
	ctx context.Context,
	root *os.Root,
	guards []*pathguard.Guard,
	baseRules []gitignoreRule,
	denied func(slashRel string) bool,
	maxFiles int,
	maxFileBytes int64,
) (files []candidateFile, truncatedAt int, err error) {
	var stack []gitignoreLayer
	if len(baseRules) > 0 {
		stack = append(stack, gitignoreLayer{baseDir: "", rules: baseRules})
	}
	if rootRules := loadGitignoreRules(root, ".gitignore"); len(rootRules) > 0 {
		stack = append(stack, gitignoreLayer{baseDir: "", rules: rootRules})
	}

	err = fs.WalkDir(root.FS(), ".", func(slashPath string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if slashPath == "." {
			return nil
		}

		// Pop any nested .gitignore layers whose directory we have exited.
		for len(stack) > 0 && stack[len(stack)-1].baseDir != "" {
			layerDir := stack[len(stack)-1].baseDir
			if slashPath != layerDir && !strings.HasPrefix(slashPath, layerDir+"/") {
				stack = stack[:len(stack)-1]
				continue
			}
			break
		}

		isDir := d.IsDir()
		if neverIndexed(slashPath, d, denied) {
			if isDir {
				return fs.SkipDir
			}
			return nil
		}

		relOS := filepath.FromSlash(slashPath)
		if isDir && pathguard.CheckAll(guards, relOS) != nil {
			return fs.SkipDir
		}

		if isIgnoredByStack(stack, slashPath, isDir) {
			if isDir {
				return fs.SkipDir
			}
			return nil
		}

		if isDir {
			if rules := loadGitignoreRules(root, filepath.Join(relOS, ".gitignore")); len(rules) > 0 {
				stack = append(stack, gitignoreLayer{baseDir: slashPath, rules: rules})
			}
			return nil
		}

		info, ok := regularFileInfo(d)
		if !ok || info.Size() > maxFileBytes {
			return nil
		}
		if len(files) >= maxFiles {
			truncatedAt = maxFiles
			return fs.SkipAll
		}
		files = append(files, candidateFile{rel: slashPath, stat: statOf(info)})
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(files, func(a, b candidateFile) int { return cmp.Compare(a.rel, b.rel) })
	return files, truncatedAt, nil
}

// regularFileInfo stats a walked entry and reports whether it is a regular
// file. Files that vanish or cannot be stat'ed are skipped, not errors.
func regularFileInfo(d fs.DirEntry) (fs.FileInfo, bool) {
	info, err := d.Info()
	if err != nil {
		return nil, false
	}
	return info, info.Mode().IsRegular()
}

// readAndHashFile reads one candidate through root and returns its metadata and
// bytes, so the caller parses exactly what was hashed. ok is false for files
// that are blocked, gone, too large or binary.
func readAndHashFile(
	root *os.Root,
	guards []*pathguard.Guard,
	slashRel string,
	maxFileBytes int64,
) (sf ScannedFile, data []byte, ok bool) {
	relOS := filepath.FromSlash(slashRel)
	// Hardlink check against ~/.kode (via pathguard device+inode comparison).
	if pathguard.CheckAll(guards, relOS) != nil {
		return ScannedFile{}, nil, false
	}

	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ScannedFile{}, nil, false
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxFileBytes {
		return ScannedFile{}, nil, false
	}

	// Sniff before reading the rest, so a binary file costs one small read.
	// ponytail: binary files are not stored, so each sync opens them again;
	// store a marker row if repositories with many binaries get slow.
	data, err = io.ReadAll(io.LimitReader(f, binaryCheckBytes))
	if err != nil || bytes.IndexByte(data, 0) >= 0 {
		return ScannedFile{}, nil, false
	}
	rest, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1-int64(len(data))))
	if err != nil {
		return ScannedFile{}, nil, false
	}
	data = append(data, rest...)
	if int64(len(data)) > maxFileBytes {
		return ScannedFile{}, nil, false
	}

	sum := sha256.Sum256(data)
	st := statOf(info)
	return ScannedFile{
		RelPath:   slashRel,
		SHA256:    hex.EncodeToString(sum[:]),
		Language:  DetectLanguage(slashRel),
		LineCount: countLinesBytes(data),
		ByteSize:  len(data),
		ModTimeNs: st.modTimeNs,
		Inode:     st.inode,
	}, data, true
}

// hashedFile is a read candidate: its metadata, and its bytes for parsing.
type hashedFile struct {
	file ScannedFile
	data []byte
}

// readFilesParallel reads and hashes rels with workers goroutines. Files that
// cannot be read are left out; the result is sorted by path.
func readFilesParallel(
	ctx context.Context,
	root *os.Root,
	guards []*pathguard.Guard,
	rels []string,
	maxFileBytes int64,
) ([]hashedFile, error) {
	workers := min(max(2, runtime.GOMAXPROCS(0)), len(rels))
	jobs := make(chan string)
	var mu sync.Mutex
	out := make([]hashedFile, 0, len(rels))
	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			defer crash.Recover()
			for rel := range jobs {
				if sf, data, ok := readAndHashFile(root, guards, rel, maxFileBytes); ok {
					mu.Lock()
					out = append(out, hashedFile{file: sf, data: data})
					mu.Unlock()
				}
			}
		})
	}
send:
	for _, rel := range rels {
		select {
		case <-ctx.Done():
			break send
		case jobs <- rel:
		}
	}
	close(jobs)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b hashedFile) int { return cmp.Compare(a.file.RelPath, b.file.RelPath) })
	return out, nil
}

func countLinesBytes(data []byte) int {
	if len(data) == 0 {
		return 0
	}
	n := bytes.Count(data, []byte{'\n'})
	if data[len(data)-1] != '\n' {
		n++
	}
	return n
}

// DetectLanguage classifies a file path into kode's Tree-sitter grammar names.
func DetectLanguage(slashPath string) string {
	ext := strings.ToLower(path.Ext(slashPath))
	switch ext {
	case ".go":
		return "go"
	case ".ts", ".mts", ".cts":
		return "typescript"
	case ".tsx":
		return "tsx"
	case ".js", ".mjs", ".cjs", ".jsx":
		return "javascript"
	case ".py", ".pyi":
		return "python"
	case ".rs":
		return "rust"
	case ".sql":
		return "sql"
	case ".sh", ".bash", ".zsh":
		return "bash"
	default:
		return "text"
	}
}

type gitignoreRule struct {
	negated  bool
	dirOnly  bool
	anchored bool
	pattern  string
	segments []string
}

type gitignoreLayer struct {
	baseDir string
	rules   []gitignoreRule
}

func loadGitignoreRules(root *os.Root, relOS string) []gitignoreRule {
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || info.Size() > maxGitignoreBytes {
		return nil
	}

	raw, err := io.ReadAll(io.LimitReader(f, maxGitignoreBytes))
	if err != nil {
		return nil
	}
	return parseGitignore(string(raw))
}

// gitClassReplacer rewrites the bracket expressions git accepts and path.Match
// does not: "!" negation, "]" first in a class and the named classes. Escapes
// are listed so that an escaped bracket stays as written.
var gitClassReplacer = strings.NewReplacer(
	`\\`, `\\`, `\[`, `\[`,
	`[!]`, `[^\]`, `[^]`, `[^\]`, `[]`, `[\]`, `[!`, `[^`,
	`[:alpha:]`, `a-zA-Z`, `[:digit:]`, `0-9`, `[:alnum:]`, `a-zA-Z0-9`, `[:xdigit:]`, `0-9a-fA-F`,
	`[:upper:]`, `A-Z`, `[:lower:]`, `a-z`, `[:space:]`, " \t", `[:blank:]`, " \t",
)

// foldPathCase lowers patterns and paths on macOS, where git sets
// core.ignorecase for the case-insensitive file system.
// ponytail: decided by platform; read core.ignorecase if a case-sensitive
// volume or a Windows port needs it.
func foldPathCase(s string) string {
	if runtime.GOOS == "darwin" {
		return strings.ToLower(s)
	}
	return s
}

func parseGitignore(text string) []gitignoreRule {
	var rules []gitignoreRule
	for rawLine := range strings.SplitSeq(strings.ReplaceAll(text, "\r\n", "\n"), "\n") {
		line := strings.TrimRight(rawLine, " \t")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negated := false
		if strings.HasPrefix(line, "!") {
			negated = true
			line = line[1:]
		}
		line = foldPathCase(gitClassReplacer.Replace(line))

		dirOnly := false
		if strings.HasSuffix(line, "/") {
			dirOnly = true
			line = strings.TrimRight(line, "/")
		}
		if line == "" {
			continue
		}

		anchored := false
		if strings.HasPrefix(line, "/") {
			anchored = true
			line = strings.TrimLeft(line, "/")
		} else if strings.Contains(line, "/") {
			anchored = true
		}

		segs := splitCleanSegments(line)
		if len(segs) == 0 {
			continue
		}
		rules = append(rules, gitignoreRule{
			negated:  negated,
			dirOnly:  dirOnly,
			anchored: anchored,
			pattern:  line,
			segments: segs,
		})
	}
	return rules
}

func isIgnoredByStack(stack []gitignoreLayer, slashPath string, isDir bool) bool {
	ignored := false
	for _, layer := range stack {
		rel := slashPath
		if layer.baseDir != "" {
			if rel == layer.baseDir {
				continue
			}
			prefix := layer.baseDir + "/"
			if !strings.HasPrefix(rel, prefix) {
				continue
			}
			rel = strings.TrimPrefix(rel, prefix)
		}
		rel = foldPathCase(rel)
		for _, r := range layer.rules {
			if r.matches(rel, isDir) {
				ignored = !r.negated
			}
		}
	}
	return ignored
}

func (r gitignoreRule) matches(relSlash string, isDir bool) bool {
	if r.dirOnly && !isDir {
		return false
	}
	candSegs := splitCleanSegments(relSlash)
	if len(candSegs) == 0 {
		return false
	}
	if !r.anchored {
		base := candSegs[len(candSegs)-1]
		ok, err := path.Match(r.pattern, base)
		return err == nil && ok
	}
	return matchMemoizedSegments(r.segments, candSegs)
}

func splitCleanSegments(p string) []string {
	if p == "" || p == "." {
		return nil
	}
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" && part != "." {
			out = append(out, part)
		}
	}
	return out
}

// matchMemoizedSegments matches gitignore path segments with O(P * C^2) dynamic
// programming so adversarial "**/**/**/**" patterns never blow up exponentially.
func matchMemoizedSegments(pat, cand []string) bool {
	memo := make([]int8, (len(pat)+1)*(len(cand)+1))
	var dp func(i, j int) bool
	dp = func(i, j int) bool {
		idx := i*(len(cand)+1) + j
		if memo[idx] != 0 {
			return memo[idx] > 0
		}
		var ok bool
		switch {
		case i == len(pat):
			ok = j == len(cand)
		case pat[i] == "**" && i == len(pat)-1:
			ok = j < len(cand) // "gen/**" is what is inside gen, not gen itself
		case pat[i] == "**":
			for k := j; k <= len(cand) && !ok; k++ {
				ok = dp(i+1, k)
			}
		case j < len(cand):
			m, err := path.Match(pat[i], cand[j])
			ok = err == nil && m && dp(i+1, j+1)
		}
		if ok {
			memo[idx] = 1
		} else {
			memo[idx] = -1
		}
		return ok
	}
	return dp(0, 0)
}
