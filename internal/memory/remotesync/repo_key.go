// Package remotesync implements the kode_rest_v1 memory synchronization client
// (remote_repo_key resolution, remote.yaml trust confirmation, ordered UUIDv7
// outbox push, and /facts/snapshot + /facts/feed mirror pull).
package remotesync

import (
	"bytes"
	"cmp"
	"compress/zlib"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
	"github.com/OplaTech-Studio/kode/internal/pathguard"
)

const (
	// A root-commit walk only runs for repositories without an origin and
	// stops at the first packed object; these caps keep a hostile git dir
	// (deep chains, zlib bombs) from stalling a memory tool call.
	maxCommitWalkDepth  = 1000
	maxLooseObjectBytes = 64 << 10
	remoteTrustFileName = "remote.yaml"
	folderKeyFileName   = "folder-key.yaml"
	folderKeyPrefix     = "folder:"
)

// caseInsensitiveHosts serve repository paths case-insensitively, so the path
// is lowercased too and every clone maps to one remote_repo_key.
var caseInsensitiveHosts = map[string]bool{
	"github.com":    true,
	"gitlab.com":    true,
	"bitbucket.org": true,
}

var (
	// ErrNoRemoteRepoKey is returned when a repository has neither an origin URL nor a readable root commit.
	ErrNoRemoteRepoKey = errors.New("this folder has no git origin or commit")
	// ErrRemoteRepoNotTrusted is returned when the user declines (or cannot answer) remote_repo_key confirmation.
	ErrRemoteRepoNotTrusted = errors.New("remote_repo_key is not confirmed for this workspace")
	// ErrCodeIndexNeedsGit is returned when remote code indexing is requested for
	// a folder without a git origin or commit.
	ErrCodeIndexNeedsGit = errors.New("remote code index needs git")
)

// IsFolderKey reports whether key identifies a folder without a git origin or commit.
func IsFolderKey(key string) bool {
	return strings.HasPrefix(key, folderKeyPrefix)
}

// FolderName returns the display name of projectRoot on the memory server
// (its base name collapsed to one line), or "" when projectRoot has none.
func FolderName(projectRoot string) string {
	trimmed := strings.TrimSpace(projectRoot)
	if trimmed == "" {
		return ""
	}
	base := filepath.Base(trimmed)
	if base == "" || base == "." {
		return ""
	}
	return strings.Join(strings.Fields(base), " ")
}

type remoteTrustRecord struct {
	Trusted       bool   `yaml:"trusted"`
	RemoteRepoKey string `yaml:"remote_repo_key"`
	ProjectID     string `yaml:"project_id"`
	ServerURL     string `yaml:"server_url,omitempty"`
	// Code records the separate consent to upload source code for
	// RemoteRepoKey to ServerURL. Files written before it existed read as false.
	Code bool `yaml:"code,omitempty"`
	// Work is whether the conversations and plans are shared too: workOn, workOff,
	// or "" while nobody has decided.
	Work string `yaml:"work,omitempty"`
}

const (
	workOn  = "shared"
	workOff = "private"
	// workHinted is undecided too: the user was told once how to share.
	workHinted = "undecided"
)

// ProjectIDForKey hashes remoteRepoKey into a Graphiti-safe project_id ([a-z0-9-], no "__").
func ProjectIDForKey(remoteRepoKey string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(remoteRepoKey)))
	return "kode-" + hex.EncodeToString(sum[:])[:32]
}

// NormalizeOriginURL canonicalizes a git origin URL by stripping scheme, userinfo,
// default ports (22/80/443), and trailing ".git", and lowercasing the hostname
// (and the path on hosts that ignore path case, such as github.com).
func NormalizeOriginURL(raw string) string {
	key := normalizeOriginURL(raw)
	host, repoPath, _ := strings.Cut(key, "/")
	if caseInsensitiveHosts[host] {
		return host + "/" + strings.ToLower(repoPath)
	}
	return key
}

func normalizeOriginURL(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}

	// SCP-style git URL: [user@]host:org/repo(.git) where ':' precedes the first '/'.
	if !strings.Contains(s, "://") {
		colon := strings.IndexByte(s, ':')
		slash := strings.IndexByte(s, '/')
		if colon > 0 && (slash < 0 || colon < slash) {
			hostPart := s[:colon]
			if at := strings.LastIndexByte(hostPart, '@'); at >= 0 {
				hostPart = hostPart[at+1:]
			}
			host := strings.ToLower(strings.TrimSpace(hostPart))
			repoPath := normalizeRepoPath(s[colon+1:])
			if host == "" || repoPath == "" {
				return ""
			}
			return host + "/" + repoPath
		}
	}

	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return ""
	}
	u.User = nil
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if host == "" {
		return ""
	}
	if port != "" && port != "80" && port != "443" && port != "22" {
		if strings.Contains(host, ":") {
			host = net.JoinHostPort(host, port)
		} else {
			host = host + ":" + port
		}
	}
	repoPath := normalizeRepoPath(u.Path)
	if repoPath == "" {
		return host
	}
	return host + "/" + repoPath
}

func normalizeRepoPath(p string) string {
	cleaned := strings.Trim(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"), "/")
	if cleaned == "" {
		return ""
	}
	cleaned = path.Clean(cleaned)
	if cleaned == "." || cleaned == "/" {
		return ""
	}
	cleaned = strings.TrimSuffix(cleaned, ".git")
	return strings.Trim(cleaned, "/")
}

func resolveKeyFromDirs(ctx context.Context, gitDir, commonDir string) (string, error) {
	if originURL := readOriginURL(filepath.Join(commonDir, "config")); originURL != "" {
		if norm := NormalizeOriginURL(originURL); norm != "" {
			return norm, nil
		}
	}

	rootSHA, err := readLooseRootCommit(ctx, gitDir, commonDir)
	if err != nil {
		return "", err
	}
	if rootSHA != "" {
		return "commit:" + rootSHA, nil
	}
	return "", ErrNoRemoteRepoKey
}

// KeyResolver caches a workspace's remote_repo_key for the process. Once a git
// key (origin or root commit) is resolved it stays cached until the git dirs or
// git config file (size or mtime) change, so a memory tool call never repeats
// the root-commit walk. While no git key exists yet, HEAD is also checked so a
// first commit in a running session is seen without .git/config changing, and
// workspaces with a state directory fall back to a per-folder random key kept
// outside the folder itself.
type KeyResolver struct {
	projectRoot string
	stateDir    string

	mu        sync.Mutex
	cached    bool
	hasGitKey bool
	stamp     keyStamp
	key       string
	resultErr error
}

type keyStamp struct {
	gitDir, commonDir string
	cfgSize           int64
	cfgMod            time.Time
	head              string
}

// NewWorkspaceKeyResolver returns a resolver for the workspace's project root
// and state directory, allowing non-git folders to receive a folder key.
func NewWorkspaceKeyResolver(ws config.WorkspacePaths) *KeyResolver {
	return &KeyResolver{
		projectRoot: cmp.Or(ws.ProjectRoot, ws.WorktreeRoot),
		stateDir:    ws.ProjectStateDir,
	}
}

// Key returns the cached or freshly resolved remote_repo_key.
func (r *KeyResolver) Key(ctx context.Context) (string, error) {
	gitDir, commonDir, gitOK := resolveGitDirs(r.projectRoot)
	if !gitOK && r.stateDir == "" {
		return "", ErrNoRemoteRepoKey
	}
	var stamp keyStamp
	if gitOK {
		stamp.gitDir, stamp.commonDir = gitDir, commonDir
		if info, err := os.Stat(filepath.Join(commonDir, "config")); err == nil {
			stamp.cfgSize, stamp.cfgMod = info.Size(), info.ModTime()
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached && r.hasGitKey && r.stamp == stamp {
		return r.key, r.resultErr
	}
	if gitOK {
		stamp.head = headCommit(gitDir, commonDir)
	}
	if r.cached && !r.hasGitKey && r.stamp == stamp {
		return r.key, r.resultErr
	}

	key, err := "", ErrNoRemoteRepoKey
	if gitOK {
		key, err = resolveKeyFromDirs(ctx, gitDir, commonDir)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
	}
	if err == nil {
		// Subsequent commits keep the same root commit, so do not tie the
		// cached git key to HEAD.
		stamp.head = ""
		r.cached, r.hasGitKey, r.stamp, r.key, r.resultErr = true, true, stamp, key, nil
		return key, nil
	}
	if errors.Is(err, ErrNoRemoteRepoKey) && r.stateDir != "" {
		key, err = resolveFolderKey(r.projectRoot, r.stateDir)
		if err != nil && !errors.Is(err, ErrNoRemoteRepoKey) {
			return "", err
		}
	}
	r.cached, r.hasGitKey, r.stamp, r.key, r.resultErr = true, false, stamp, key, err
	return key, err
}

type folderKeyRecord struct {
	Key   string `yaml:"key"`
	Root  string `yaml:"root"`
	Inode string `yaml:"inode,omitempty"`
}

// resolveFolderKey returns the random folder:<id> key stored in stateDir for
// projectRoot. The record pins the canonical folder path and directory inode so
// a folder copied with its state (or replaced at the same path) mints a fresh
// key instead of writing into the original folder's memory.
func resolveFolderKey(projectRoot, stateDir string) (string, error) {
	if strings.TrimSpace(projectRoot) == "" || strings.TrimSpace(stateDir) == "" {
		return "", ErrNoRemoteRepoKey
	}
	resolvedRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return "", ErrNoRemoteRepoKey
	}
	info, err := os.Stat(resolvedRoot)
	if err != nil || !info.IsDir() {
		return "", ErrNoRemoteRepoKey
	}
	inode := dirInode(info)
	keyPath := filepath.Join(stateDir, folderKeyFileName)

	rec, exists, err := loadFolderKey(keyPath)
	if err != nil {
		return "", err
	}
	if exists && folderKeyMatches(rec, resolvedRoot, inode) {
		return rec.Key, nil
	}

	unlock, err := config.LockFile(keyPath)
	if err != nil {
		return "", err
	}
	defer unlock()

	rec, exists, err = loadFolderKey(keyPath)
	if err != nil {
		return "", err
	}
	if exists && folderKeyMatches(rec, resolvedRoot, inode) {
		return rec.Key, nil
	}

	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate folder key: %w", err)
	}
	key := folderKeyPrefix + hex.EncodeToString(raw[:])
	if err := writeFolderKey(keyPath, folderKeyRecord{Key: key, Root: resolvedRoot, Inode: inode}); err != nil {
		return "", err
	}
	return key, nil
}

func dirInode(info fs.FileInfo) string {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st.Ino == 0 {
		return ""
	}
	return fmt.Sprint(st.Ino)
}

func folderKeyMatches(rec folderKeyRecord, resolvedRoot, inode string) bool {
	if !isValidFolderKey(rec.Key) || rec.Root != resolvedRoot {
		return false
	}
	return rec.Inode == "" || inode == "" || rec.Inode == inode
}

func isValidFolderKey(key string) bool {
	id, ok := strings.CutPrefix(key, folderKeyPrefix)
	return ok && len(id) == 32 && isHex(id)
}

func loadFolderKey(keyPath string) (folderKeyRecord, bool, error) {
	raw, err := config.ReadRegularFile(keyPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return folderKeyRecord{}, false, nil
		}
		return folderKeyRecord{}, false, fmt.Errorf("read folder key %s: %w", keyPath, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return folderKeyRecord{}, false, nil
	}
	var rec folderKeyRecord
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return folderKeyRecord{}, false, fmt.Errorf("decode folder key %s: %w", keyPath, err)
	}
	return rec, true, nil
}

func writeFolderKey(keyPath string, rec folderKeyRecord) error {
	encoded, err := yaml.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal %s: %w", folderKeyFileName, err)
	}
	if err := config.AtomicWriteFile(keyPath, encoded, 0o600); err != nil {
		return fmt.Errorf("save %s: %w", folderKeyFileName, err)
	}
	return nil
}

// KeyOrEmpty is Key without the error, for binding outbox rows ("" = unknown).
func (r *KeyResolver) KeyOrEmpty(ctx context.Context) string {
	key, err := r.Key(ctx)
	if err != nil {
		return ""
	}
	return key
}

// OriginKey returns the normalized git origin URL when this workspace has one,
// or "" without walking commits or creating a folder key.
func (r *KeyResolver) OriginKey() string {
	_, commonDir, ok := resolveGitDirs(r.projectRoot)
	if !ok {
		return ""
	}
	return NormalizeOriginURL(readOriginURL(filepath.Join(commonDir, "config")))
}

func resolveGitDirs(projectRoot string) (gitDir, commonDir string, ok bool) {
	if strings.TrimSpace(projectRoot) == "" {
		return "", "", false
	}
	resolvedRoot, err := filepath.EvalSymlinks(projectRoot)
	if err != nil {
		return "", "", false
	}
	dotGit := filepath.Join(resolvedRoot, ".git")
	info, err := os.Lstat(dotGit)
	if err != nil {
		return "", "", false
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", "", false
	}
	if info.IsDir() {
		return dotGit, dotGit, true
	}

	raw, err := config.ReadRegularFile(dotGit)
	if err != nil {
		return "", "", false
	}
	first, _, _ := strings.Cut(string(raw), "\n")
	spec, found := strings.CutPrefix(strings.TrimSpace(first), "gitdir:")
	if !found {
		return "", "", false
	}
	gd, ok := config.ResolvePath(resolvedRoot, spec)
	if !ok {
		return "", "", false
	}

	commonRaw, cErr := config.ReadRegularFile(filepath.Join(gd, "commondir"))
	if cErr != nil {
		// No commondir: a gitdir inside the project, or a submodule whose
		// gitdir lives in the superproject's modules dir and whose
		// core.worktree points back at this project root.
		if pathguard.LexicallyWithin(resolvedRoot, gd) || isSubmoduleGitDirFor(gd, resolvedRoot) {
			return gd, gd, true
		}
		return "", "", false
	}
	cLine, _, _ := strings.Cut(string(commonRaw), "\n")
	cd, ok := config.ResolvePath(gd, cLine)
	if !ok || filepath.Dir(gd) != filepath.Join(cd, "worktrees") {
		return "", "", false
	}
	backRaw, bErr := config.ReadRegularFile(filepath.Join(gd, "gitdir"))
	if bErr != nil {
		return "", "", false
	}
	backLine, _, _ := strings.Cut(string(backRaw), "\n")
	back, ok := config.ResolvePath(gd, backLine)
	if !ok || back != dotGit {
		return "", "", false
	}
	return gd, cd, true
}

// isSubmoduleGitDirFor reports whether gitDir is a submodule's git dir under
// some superproject's .git/modules/ whose core.worktree resolves to
// projectRoot. The .git file is untrusted; git's own back-pointer is what
// makes it trustworthy.
func isSubmoduleGitDirFor(gitDir, projectRoot string) bool {
	if !strings.Contains(filepath.ToSlash(gitDir), "/.git/modules/") {
		return false
	}
	wt := readGitConfigValue(filepath.Join(gitDir, "config"), "core", "worktree")
	if wt == "" {
		return false
	}
	back, ok := config.ResolvePath(gitDir, wt)
	return ok && back == projectRoot
}

func readOriginURL(gitConfigPath string) string {
	return readGitConfigValue(gitConfigPath, `remote "origin"`, "url")
}

// readGitConfigValue returns the last value of key in [section] ("core" or
// `remote "origin"`) of a git config file, or "" when absent.
func readGitConfigValue(gitConfigPath, section, key string) string {
	raw, err := config.ReadRegularFile(gitConfigPath)
	if err != nil {
		return ""
	}
	inSection := false
	val := ""
	for line := range strings.SplitSeq(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") {
			end := strings.IndexByte(trimmed, ']')
			if end < 0 {
				inSection = false
				continue
			}
			inSection = isGitConfigSection(strings.TrimSpace(trimmed[1:end]), section)
			continue
		}
		if !inSection || trimmed == "" || trimmed[0] == '#' || trimmed[0] == ';' {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if ok && strings.EqualFold(strings.TrimSpace(k), key) {
			val = config.GitConfigString(v)
		}
	}
	return val
}

// isGitConfigSection compares a section header with want: the section name is
// case-insensitive, the quoted subsection is not.
func isGitConfigSection(sec, want string) bool {
	wantName, wantSub, _ := strings.Cut(want, " ")
	name, sub, _ := strings.Cut(sec, " ")
	return strings.EqualFold(name, wantName) && strings.TrimSpace(sub) == wantSub
}

// headCommit returns the commit HEAD points at, or "" when it cannot be read.
func headCommit(gitDir, commonDir string) string {
	headRaw, err := config.ReadRegularFile(filepath.Join(gitDir, "HEAD"))
	if err != nil {
		return ""
	}
	headLine, _, _ := strings.Cut(string(headRaw), "\n")
	headLine = strings.TrimSpace(headLine)

	curSHA := ""
	if ref, isRef := strings.CutPrefix(headLine, "ref:"); isRef {
		curSHA = resolveGitRef(commonDir, strings.TrimSpace(ref))
	} else if isHexSHA(headLine) {
		curSHA = strings.ToLower(headLine)
	}
	if !isHexSHA(curSHA) {
		return ""
	}
	return curSHA
}

// readLooseRootCommit walks first parents from HEAD through loose objects.
// It returns "" when the chain leaves loose objects or exceeds the depth cap,
// and an error only when ctx ends.
func readLooseRootCommit(ctx context.Context, gitDir, commonDir string) (string, error) {
	curSHA := headCommit(gitDir, commonDir)
	if curSHA == "" {
		return "", nil
	}

	visited := make(map[string]bool)
	for range maxCommitWalkDepth {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if visited[curSHA] {
			return "", nil
		}
		visited[curSHA] = true

		parent, ok := readFirstCommitParent(commonDir, curSHA)
		if !ok {
			return "", nil
		}
		if parent == "" {
			return curSHA, nil
		}
		curSHA = parent
	}
	return "", nil
}

func resolveGitRef(commonDir, ref string) string {
	cleaned := filepath.Clean(filepath.FromSlash(ref))
	if strings.HasPrefix(cleaned, "..") || filepath.IsAbs(cleaned) {
		return ""
	}
	if raw, err := config.ReadRegularFile(filepath.Join(commonDir, cleaned)); err == nil {
		line, _, _ := strings.Cut(string(raw), "\n")
		line = strings.ToLower(strings.TrimSpace(line))
		if isHexSHA(line) {
			return line
		}
	}
	packed, err := config.ReadRegularFile(filepath.Join(commonDir, "packed-refs"))
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(packed), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' || line[0] == '^' {
			continue
		}
		sha, name, ok := strings.Cut(line, " ")
		if ok && strings.TrimSpace(name) == ref && isHexSHA(sha) {
			return strings.ToLower(sha)
		}
	}
	return ""
}

func readFirstCommitParent(commonDir, sha string) (parent string, ok bool) {
	if len(sha) < 4 {
		return "", false
	}
	objPath := filepath.Join(commonDir, "objects", sha[:2], sha[2:])
	compressed, err := config.ReadRegularFile(objPath)
	if err != nil {
		return "", false
	}
	zr, err := zlib.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return "", false
	}
	defer func() { _ = zr.Close() }()

	raw, err := io.ReadAll(io.LimitReader(zr, maxLooseObjectBytes+1))
	if err != nil || len(raw) > maxLooseObjectBytes {
		return "", false
	}
	nul := bytes.IndexByte(raw, 0)
	if nul < 0 || !bytes.HasPrefix(raw[:nul], []byte("commit ")) {
		return "", false
	}
	body := string(raw[nul+1:])
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			break
		}
		if p, found := strings.CutPrefix(line, "parent "); found {
			p = strings.ToLower(strings.TrimSpace(p))
			if isHexSHA(p) {
				return p, true
			}
			return "", false
		}
	}
	return "", true
}

func isHexSHA(s string) bool {
	return (len(s) == 40 || len(s) == 64) && isHex(s)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return len(s) > 0
}

// CheckRemoteTrust loads ~/.kode/projects/<repo-id>/remote.yaml and reports
// whether currentKey is already trusted, along with any previously trusted key
// and the server URL recorded with it.
func CheckRemoteTrust(trustPath, currentKey string) (trusted bool, previousKey, serverURL string, err error) {
	rec, err := loadRemoteTrust(trustPath)
	if err != nil {
		return false, "", "", err
	}
	if rec.Trusted && subtle.ConstantTimeCompare([]byte(rec.RemoteRepoKey), []byte(currentKey)) == 1 {
		return true, rec.RemoteRepoKey, rec.ServerURL, nil
	}
	return false, rec.RemoteRepoKey, rec.ServerURL, nil
}

// RemoteTrust is this checkout's remote.yaml as /permissions shows it.
type RemoteTrust struct {
	Trusted       bool
	RemoteRepoKey string
	ServerURL     string
	// Code is the consent to upload source code to ServerURL.
	Code bool
}

// LoadRemoteTrust reads remote.yaml of the project state dir; a missing file
// is the zero RemoteTrust.
func LoadRemoteTrust(projectStateDir string) (RemoteTrust, error) {
	rec, err := loadRemoteTrust(filepath.Join(projectStateDir, remoteTrustFileName))
	if err != nil {
		return RemoteTrust{}, err
	}
	return RemoteTrust{Trusted: rec.Trusted, RemoteRepoKey: rec.RemoteRepoKey, ServerURL: rec.ServerURL, Code: rec.Code}, nil
}

// RevokeRemoteTrust marks remote.yaml of the project state dir untrusted and
// drops the code upload consent. The key stays recorded, so a later trust of
// a different key is still seen as a changed key. A missing file is left
// missing.
func RevokeRemoteTrust(projectStateDir string) error {
	trustPath := filepath.Join(projectStateDir, remoteTrustFileName)
	rec, err := loadRemoteTrust(trustPath)
	if err != nil || rec.RemoteRepoKey == "" {
		return err
	}
	rec.Trusted, rec.Code, rec.Work = false, false, ""
	return writeRemoteTrust(trustPath, rec)
}

// loadRemoteTrust reads remote.yaml; a missing or empty file is the zero record.
func loadRemoteTrust(trustPath string) (remoteTrustRecord, error) {
	raw, err := config.ReadRegularFile(trustPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return remoteTrustRecord{}, nil
		}
		return remoteTrustRecord{}, fmt.Errorf("read remote trust %s: %w", trustPath, err)
	}
	var rec remoteTrustRecord
	if len(bytes.TrimSpace(raw)) == 0 {
		return rec, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&rec); err != nil {
		return remoteTrustRecord{}, fmt.Errorf("decode remote trust %s: %w", trustPath, err)
	}
	return rec, nil
}

// SaveRemoteTrust atomically writes remote.yaml (0600) recording confirmation
// for remoteRepoKey and the server it syncs with. Consent to upload code is
// not carried over: a new key or server asks for it again.
func SaveRemoteTrust(trustPath, remoteRepoKey, projectID, serverURL string) error {
	return writeRemoteTrust(trustPath, remoteTrustRecord{
		Trusted:       true,
		RemoteRepoKey: remoteRepoKey,
		ProjectID:     projectID,
		ServerURL:     serverURL,
	})
}

func writeRemoteTrust(trustPath string, rec remoteTrustRecord) error {
	if err := os.MkdirAll(filepath.Dir(trustPath), 0o700); err != nil {
		return fmt.Errorf("create project state dir: %w", err)
	}
	encoded, err := yaml.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal remote.yaml: %w", err)
	}
	if err := config.AtomicWriteFile(trustPath, encoded, 0o600); err != nil {
		return fmt.Errorf("save remote.yaml: %w", err)
	}
	return nil
}
