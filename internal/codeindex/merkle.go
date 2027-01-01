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
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/crash"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

const (
	defaultMaxIndexedFileBytes = 1 << 20 // 1 MiB per source file
	defaultMaxIndexedFiles     = 25_000
	binaryCheckBytes           = 8192
	maxUnseenNamed             = 5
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
	"*.env", // prod.env, which docker compose reads
	"credentials", "credentials.*",
	"*.pem", "*.key", "*.ppk", "*.ovpn", "*.p12", "*.pfx", "*.p8", "*.jks", "*.keystore", "*.kdbx",
	"id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*",
	"*.tfstate*", "*.tfvars*",
	".pgpass", ".htpasswd", ".netrc", ".npmrc", ".pypirc", ".git-credentials",
	"kubeconfig", "kubeconfig.*", "*.kubeconfig",
	"secrets", "secrets.*", "*.secret", "*.secrets",
	"client_secret*.json", "service_account*.json", "service-account*.json", "serviceaccount*.json", "*-adminsdk-*.json", // of Google
	".my.cnf", ".s3cfg", ".boto", ".dockercfg", ".vault_pass*",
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
	return isSymlinkEntry(d) || isGitMetadata(slashPath, name) ||
		unprintablePath(name) || (!d.IsDir() && isSecretFile(name)) || denied(slashPath)
}

// walkCandidates walks root for the files to index, sorted by path. When more than
// maxFiles files qualify, the walk stops and truncatedAt is maxFiles.
func walkCandidates(
	ctx context.Context,
	root *os.Root,
	guards []*pathguard.Guard,
	rules *gitignore.Stack,
	denied func(slashRel string) bool,
	maxFiles int,
	maxFileBytes int64,
) (*candidateWalk, error) {
	w := &candidateWalk{
		ctx:          ctx,
		guards:       guards,
		rules:        rules,
		denied:       denied,
		maxFiles:     maxFiles,
		maxFileBytes: maxFileBytes,
	}
	if err := fs.WalkDir(root.FS(), ".", w.visit); err != nil {
		return nil, err
	}
	slices.SortFunc(w.files, func(a, b candidateFile) int { return cmp.Compare(a.rel, b.rel) })
	return w, nil
}

type candidateWalk struct {
	ctx          context.Context
	guards       []*pathguard.Guard
	rules        *gitignore.Stack
	denied       func(slashRel string) bool
	maxFiles     int
	maxFileBytes int64
	files        []candidateFile
	truncatedAt  int
	unseen       []unseenPath
}

// unseenPath is a source file, a note or a directory that somebody would look for and that the
// walk leaves out. What is no source is often large, and is not missed.
type unseenPath struct {
	rel, why string
}

// unseenNote names what the walk left out below prefix, so that an empty result is not
// read as "it does not exist". It leaves out what denied refuses, and is "" for nothing.
func (idx *Indexer) unseenNote(unseen []unseenPath, prefix string, denied func(slashRel string) bool) string {
	var names []string
	for _, u := range unseen {
		if strings.HasPrefix(u.rel+"/", prefix) && (denied == nil || !denied(u.rel)) {
			names = append(names, quotePath(idx.name(u.rel))+" ("+u.why+")")
		}
	}
	if len(names) == 0 {
		return ""
	}
	more := ""
	if n := len(names) - maxUnseenNamed; n > 0 {
		names, more = names[:maxUnseenNamed], fmt.Sprintf(" and %d more", n)
	}
	return "\n[note: not looked through: " + strings.Join(names, ", ") + more + "; grep searches large files, too]"
}

func (w *candidateWalk) visit(slashPath string, d fs.DirEntry, walkErr error) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
	if walkErr != nil {
		if d != nil && d.IsDir() {
			w.unseen = append(w.unseen, unseenPath{slashPath, "unreadable"})
			return fs.SkipDir
		}
		return nil
	}
	if slashPath == "." {
		return nil
	}

	isDir := d.IsDir()
	if neverIndexed(slashPath, d, w.denied) {
		if isDir {
			return fs.SkipDir
		}
		return nil
	}

	relOS := filepath.FromSlash(slashPath)
	if isDir && pathguard.CheckAll(w.guards, relOS) != nil {
		return fs.SkipDir
	}

	if w.rules.Ignored(slashPath, isDir) {
		if isDir {
			return fs.SkipDir
		}
		return nil
	}

	if isDir {
		w.rules.Enter(slashPath)
		return nil
	}

	info, ok := regularFileInfo(d)
	if !ok {
		return nil
	}
	if info.Size() > w.maxFileBytes {
		if ext := strings.ToLower(path.Ext(slashPath)); DetectLanguage(slashPath) != "text" || ext == ".md" || ext == ".ipynb" {
			w.unseen = append(w.unseen, unseenPath{slashPath, "over 1 MiB"})
		}
		return nil
	}
	if len(w.files) >= w.maxFiles {
		w.truncatedAt = w.maxFiles
		return fs.SkipAll
	}
	w.files = append(w.files, candidateFile{rel: slashPath, stat: statOf(info)})
	return nil
}

// FileStamp is the stat of a file: equal stamps mean it was not written in
// between.
type FileStamp = fileStat

// SourceStamps stamps every file below root that match accepts, by its
// slash-separated path. It leaves out what the index does: ignored files,
// secret files, links and sub-agent worktrees.
func SourceStamps(ctx context.Context, ws config.WorkspacePaths, root *os.Root, match func(slashRel string) bool) (map[string]FileStamp, error) {
	guards, err := pathguard.NewGuards(ws.WorktreeRoot, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return nil, err
	}
	walked, err := walkCandidates(ctx, root, guards, gitignore.New(root, config.GitExcludeRules(ws)), func(string) bool { return false }, math.MaxInt, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	stamps := make(map[string]FileStamp)
	for _, f := range walked.files {
		if match(f.rel) {
			stamps[f.rel] = f.stat
		}
	}
	return stamps, nil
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

// DetectLanguage names the language of a file by its extension: "text" when
// kode extracts no declarations from it.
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
	case ".java":
		return "java"
	case ".c", ".h":
		return "c"
	case ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx":
		return "cpp"
	case ".cs":
		return "csharp"
	case ".kt", ".kts":
		return "kotlin"
	case ".swift":
		return "swift"
	case ".php":
		return "php"
	case ".rb", ".rake":
		return "ruby"
	case ".tf", ".hcl":
		return "hcl"
	default:
		return "text"
	}
}
