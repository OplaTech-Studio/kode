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
	"syscall"
	"time"
	"unicode"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/gitignore"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
	"github.com/OplaTech-Studio/kode/internal/tools"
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

// binaryFileExts are extensions whose contents are always binary, skipped
// before files are counted against maxFiles or opened during sync.
var binaryFileExts = map[string]bool{
	".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true,
	".bmp": true, ".ico": true, ".tif": true, ".tiff": true, ".avif": true,
	".heic": true, ".heif": true, ".icns": true, ".psd": true,
	".mp3": true, ".wav": true, ".ogg": true, ".flac": true, ".aac": true,
	".m4a": true, ".opus": true, ".wma": true,
	".mp4": true, ".m4v": true, ".mov": true, ".avi": true, ".mkv": true,
	".webm": true, ".wmv": true, ".flv": true,
	".zip": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true,
	".xz": true, ".zst": true, ".lz4": true, ".lzma": true, ".7z": true,
	".rar": true, ".cab": true, ".jar": true, ".war": true, ".ear": true,
	".whl": true, ".egg": true, ".nupkg": true, ".deb": true, ".rpm": true,
	".apk": true, ".ipa": true, ".dmg": true, ".iso": true, ".msi": true,
	".woff": true, ".woff2": true, ".ttf": true, ".otf": true, ".eot": true,
	".pdf": true, ".doc": true, ".docx": true, ".xls": true, ".xlsx": true,
	".ppt": true, ".pptx": true, ".odt": true, ".ods": true, ".odp": true,
	".pyc": true, ".pyo": true, ".class": true, ".o": true, ".obj": true,
	".a": true, ".lib": true, ".so": true, ".dylib": true, ".dll": true,
	".exe": true, ".wasm": true, ".bin": true, ".rlib": true, ".rmeta": true,
	".pdb": true, ".ilk": true, ".exp": true, ".node": true,
	".parquet": true, ".arrow": true, ".feather": true, ".orc": true, ".avro": true,
	".npy": true, ".npz": true, ".pt": true, ".pth": true, ".ckpt": true,
	".onnx": true, ".safetensors": true, ".gguf": true, ".h5": true, ".hdf5": true,
	".pkl": true, ".pickle": true, ".sqlite": true, ".sqlite3": true, ".db": true,
	".mdb": true, ".ldb": true,
}

func isBinaryFileName(name string) bool {
	return name == ".DS_Store" || binaryFileExts[strings.ToLower(path.Ext(name))]
}

// neverIndexed reports entries the walk leaves out whatever the ignore rules
// say: git metadata, sub-agent worktrees, unprintable names, secret files,
// known binary files, paths the read rules deny and symlinks. A link is never
// followed: a target worth indexing is walked under its own name, where the
// secret, deny and ignore rules see what it is.
func neverIndexed(slashPath string, d fs.DirEntry, denied func(slashRel string) bool) bool {
	name := d.Name()
	return isSymlinkEntry(d) || isGitMetadata(slashPath, name) ||
		unprintablePath(name) || (!d.IsDir() && (isSecretFile(name) || isBinaryFileName(name))) || denied(slashPath)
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
		root:         root,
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
	ctx             context.Context
	root            *os.Root
	guards          []*pathguard.Guard
	rules           *gitignore.Stack
	denied          func(slashRel string) bool
	maxFiles        int
	maxFileBytes    int64
	files           []candidateFile
	truncatedAt     int
	unseen          []unseenPath
	trimmedBinaries bool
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
	if w.trimmedBinaries && w.isUnknownBinary(slashPath) {
		return nil
	}
	if len(w.files) >= w.maxFiles {
		if !w.trimmedBinaries {
			w.trimmedBinaries = true
			w.files = slices.DeleteFunc(w.files, func(f candidateFile) bool { return w.isUnknownBinary(f.rel) })
			if w.isUnknownBinary(slashPath) {
				return nil
			}
		}
		if len(w.files) >= w.maxFiles {
			w.truncatedAt = w.maxFiles
			return fs.SkipAll
		}
	}
	w.files = append(w.files, candidateFile{rel: slashPath, stat: statOf(info)})
	return nil
}

// isUnknownBinary sniffs a file with an unrecognized extension for NUL bytes
// (or a blocked hardlink) so extensionless binaries cannot consume maxFiles.
func (w *candidateWalk) isUnknownBinary(slashRel string) bool {
	if DetectLanguage(slashRel) != "text" {
		return false
	}
	relOS := filepath.FromSlash(slashRel)
	if pathguard.CheckAll(w.guards, relOS) != nil {
		return true
	}
	f, err := w.root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !pathguard.LiesAt(w.root, relOS, info) {
		return true
	}
	var buf [binaryCheckBytes]byte
	n, _ := io.ReadFull(f, buf[:])
	return bytes.IndexByte(buf[:n], 0) >= 0
}

// FileStamp identifies a version of a file on disk: equal stamps mean it was
// not written in between. Files modified within racyMtimeWindow also carry
// their SHA-256 so same-tick same-size overwrites produce distinct stamps.
type FileStamp struct {
	stat   fileStat
	hashed bool
	sha256 [32]byte
}

func newIgnoreStack(root *os.Root, ws config.WorkspacePaths) *gitignore.Stack {
	global, repo := config.GitExcludeRules(ws)
	return gitignore.New(root, global, repo)
}

// SourceStamps stamps every file below root that match accepts, by its
// slash-separated path. It leaves out what the index does: ignored files,
// secret files, links and sub-agent worktrees.
func SourceStamps(ctx context.Context, ws config.WorkspacePaths, root *os.Root, match func(slashRel string) bool) (map[string]FileStamp, error) {
	guards, err := pathguard.NewGuards(ws.WorktreeRoot, ws.HomeDir, ws.UserHomeDir)
	if err != nil {
		return nil, err
	}
	racyAfter := time.Now().Add(-racyMtimeWindow).UnixNano()
	walked, err := walkCandidates(ctx, root, guards, newIgnoreStack(root, ws), func(string) bool { return false }, math.MaxInt, math.MaxInt64)
	if err != nil {
		return nil, err
	}
	stamps := make(map[string]FileStamp)
	for _, f := range walked.files {
		if !match(f.rel) {
			continue
		}
		stamp := FileStamp{stat: f.stat}
		if f.stat.modTimeNs > racyAfter {
			st, sum, ok := hashStampFile(root, guards, f.rel)
			if !ok {
				continue
			}
			stamp = FileStamp{stat: st, hashed: true, sha256: sum}
		}
		stamps[f.rel] = stamp
	}
	return stamps, nil
}

func hashStampFile(root *os.Root, guards []*pathguard.Guard, slashRel string) (fileStat, [32]byte, bool) {
	relOS := filepath.FromSlash(slashRel)
	if pathguard.CheckAll(guards, relOS) != nil {
		return fileStat{}, [32]byte{}, false
	}
	f, err := root.OpenFile(relOS, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return fileStat{}, [32]byte{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !pathguard.LiesAt(root, relOS, info) {
		return fileStat{}, [32]byte{}, false
	}
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fileStat{}, [32]byte{}, false
	}
	var sum [32]byte
	copy(sum[:], h.Sum(nil))
	return statOf(info), sum, true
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
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxFileBytes || !pathguard.LiesAt(root, relOS, info) {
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

// readFilesParallel reads and hashes rels, some at the same time. Files that
// cannot be read are left out; the result is sorted by path.
func readFilesParallel(
	ctx context.Context,
	root *os.Root,
	guards []*pathguard.Guard,
	rels []string,
	maxFileBytes int64,
) ([]hashedFile, error) {
	found := make([]hashedFile, len(rels))
	tools.InParallel(ctx, len(rels), max(2, runtime.GOMAXPROCS(0)), func(i int) {
		if sf, data, ok := readAndHashFile(root, guards, rels[i], maxFileBytes); ok {
			found[i] = hashedFile{file: sf, data: data}
		}
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := slices.DeleteFunc(found, func(f hashedFile) bool { return f.file.RelPath == "" })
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
