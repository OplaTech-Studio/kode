// Package remotesync implements the kode_rest_v1 memory synchronization client
// (remote_repo_key resolution, remote.yaml trust confirmation, ordered UUIDv7
// outbox push, and /facts/snapshot + /facts/feed mirror pull).
package remotesync

import (
	"bytes"
	"compress/zlib"
	"context"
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
	"time"

	"gopkg.in/yaml.v3"

	"github.com/OplaTech-Studio/kode/internal/config"
)

const (
	// A root-commit walk only runs for repositories without an origin and
	// stops at the first packed object; these caps keep a hostile git dir
	// (deep chains, zlib bombs) from stalling a memory tool call.
	maxCommitWalkDepth  = 1000
	maxLooseObjectBytes = 64 << 10
	remoteTrustFileName = "remote.yaml"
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
	ErrNoRemoteRepoKey = errors.New("cannot determine remote_repo_key: repository has no origin URL or root commit")
	// ErrRemoteRepoNotTrusted is returned when the user declines (or cannot answer) remote_repo_key confirmation.
	ErrRemoteRepoNotTrusted = errors.New("remote_repo_key is not confirmed for this workspace")
)

type remoteTrustRecord struct {
	Trusted       bool   `yaml:"trusted"`
	RemoteRepoKey string `yaml:"remote_repo_key"`
	ProjectID     string `yaml:"project_id"`
	ServerURL     string `yaml:"server_url,omitempty"`
	// Code records the separate consent to upload source code for
	// RemoteRepoKey to ServerURL. Files written before it existed read as false.
	Code bool `yaml:"code,omitempty"`
}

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

// ResolveRemoteRepoKey determines a machine-independent repository identifier
// from .git/config remote "origin" (falling back to the root commit SHA-1)
// using bounded file reads without spawning git.
func ResolveRemoteRepoKey(ctx context.Context, projectRoot string) (string, error) {
	gitDir, commonDir, ok := resolveGitDirs(projectRoot)
	if !ok {
		return "", ErrNoRemoteRepoKey
	}
	return resolveKeyFromDirs(ctx, gitDir, commonDir)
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

// KeyResolver caches a workspace's remote_repo_key for the process. The key is
// resolved again only when the git dirs or the git config file (size or
// mtime) change, so a memory tool call never repeats the root-commit walk.
type KeyResolver struct {
	projectRoot string

	mu        sync.Mutex
	cached    bool
	stamp     keyStamp
	key       string
	resultErr error
}

type keyStamp struct {
	gitDir, commonDir string
	cfgSize           int64
	cfgMod            time.Time
}

// NewKeyResolver returns a resolver for the repository at projectRoot.
func NewKeyResolver(projectRoot string) *KeyResolver {
	return &KeyResolver{projectRoot: projectRoot}
}

// NewWorkspaceKeyResolver returns a resolver for the workspace's project root.
func NewWorkspaceKeyResolver(ws config.WorkspacePaths) *KeyResolver {
	if ws.ProjectRoot != "" {
		return NewKeyResolver(ws.ProjectRoot)
	}
	return NewKeyResolver(ws.WorktreeRoot)
}

// Key returns the cached or freshly resolved remote_repo_key.
func (r *KeyResolver) Key(ctx context.Context) (string, error) {
	gitDir, commonDir, ok := resolveGitDirs(r.projectRoot)
	if !ok {
		return "", ErrNoRemoteRepoKey
	}
	stamp := keyStamp{gitDir: gitDir, commonDir: commonDir}
	if info, err := os.Stat(filepath.Join(commonDir, "config")); err == nil {
		stamp.cfgSize, stamp.cfgMod = info.Size(), info.ModTime()
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cached && r.stamp == stamp {
		return r.key, r.resultErr
	}
	key, err := resolveKeyFromDirs(ctx, gitDir, commonDir)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	r.cached, r.stamp, r.key, r.resultErr = true, stamp, key, err
	return key, err
}

// KeyOrEmpty is Key without the error, for binding outbox rows ("" = unknown).
func (r *KeyResolver) KeyOrEmpty(ctx context.Context) string {
	key, err := r.Key(ctx)
	if err != nil {
		return ""
	}
	return key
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
	gd, ok := resolveExistingPath(resolvedRoot, spec)
	if !ok {
		return "", "", false
	}

	commonRaw, cErr := config.ReadRegularFile(filepath.Join(gd, "commondir"))
	if cErr != nil {
		// No commondir: a gitdir inside the project, or a submodule whose
		// gitdir lives in the superproject's modules dir and whose
		// core.worktree points back at this project root.
		if isPathWithin(resolvedRoot, gd) || isSubmoduleGitDirFor(gd, resolvedRoot) {
			return gd, gd, true
		}
		return "", "", false
	}
	cLine, _, _ := strings.Cut(string(commonRaw), "\n")
	cd, ok := resolveExistingPath(gd, cLine)
	if !ok || filepath.Dir(gd) != filepath.Join(cd, "worktrees") {
		return "", "", false
	}
	backRaw, bErr := config.ReadRegularFile(filepath.Join(gd, "gitdir"))
	if bErr != nil {
		return "", "", false
	}
	backLine, _, _ := strings.Cut(string(backRaw), "\n")
	back, ok := resolveExistingPath(gd, backLine)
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
	back, ok := resolveExistingPath(gitDir, wt)
	return ok && back == projectRoot
}

func resolveExistingPath(baseDir, spec string) (string, bool) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return "", false
	}
	if !filepath.IsAbs(spec) {
		spec = filepath.Join(baseDir, spec)
	}
	resolved, err := filepath.EvalSymlinks(spec)
	return resolved, err == nil
}

func isPathWithin(baseDir, target string) bool {
	rel, err := filepath.Rel(baseDir, target)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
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
			val = stripGitConfigValue(v)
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

func stripGitConfigValue(v string) string {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c == '"':
			inQuote = !inQuote
		case c == '\\' && i+1 < len(v):
			i++
			b.WriteByte(v[i])
		case !inQuote && (c == '#' || c == ';'):
			return strings.TrimSpace(b.String())
		default:
			b.WriteByte(c)
		}
	}
	return strings.TrimSpace(b.String())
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
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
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
	rec.Trusted, rec.Code = false, false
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
	dir := filepath.Dir(trustPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create project state dir: %w", err)
	}
	encoded, err := yaml.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal remote.yaml: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".remote-*")
	if err != nil {
		return fmt.Errorf("create temp remote.yaml: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()

	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write remote.yaml: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close remote.yaml: %w", err)
	}
	if err := os.Rename(tmpName, trustPath); err != nil {
		return fmt.Errorf("save remote.yaml: %w", err)
	}
	return nil
}
