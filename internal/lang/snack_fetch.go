package lang

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// LockFileName is the file that pins every remote snack a project uses to
// the exact content that was first fetched. It belongs in version control.
const LockFileName = "gecko.lock"

// maxSnackBytes bounds a downloaded snack. Snacks are small text files; a
// larger response is a mistake or an attack.
const maxSnackBytes = 1 << 20

// EnvSnackCache overrides where downloaded snacks are cached.
const EnvSnackCache = "GECKO_SNACK_CACHE"

// snackHTTPClient fetches remote snacks. Redirects are followed only to
// HTTPS URLs. Tests replace it.
var snackHTTPClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("refusing redirect to non-HTTPS URL %s", req.URL)
		}
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// SnackSource describes a resolved snack location
type SnackSource struct {
	Kind      string // "local", "https", "git", "registry"
	RawURL    string // normalized URL or path
	CachePath string
	SHA256    string // content hash, remote snacks only
	// Pinned is true when this fetch added or moved the lock entry.
	Pinned bool
}

// SnackFetcher resolves snack sources. Remote content is pinned in a lock
// file: the first fetch of a source records its hash, and from then on only
// content with that hash is accepted until the pin is moved with Update.
type SnackFetcher struct {
	// CacheDir holds downloaded snacks, named by content hash.
	CacheDir string
	// LockPath is the lock file. Empty means remote snacks are fetched and
	// size-checked but not pinned (used by one-off inspection commands).
	LockPath string
	// Update re-fetches remote sources and moves their pins.
	Update bool
	// Frozen refuses remote sources that are not already in the lock file,
	// so an unattended run can never trust new code on first sight.
	Frozen bool
}

// EnvFrozenLock makes evaluation fail on a remote snack that is not already
// pinned in gecko.lock. Intended for CI and other unattended runs.
const EnvFrozenLock = "GECKO_FROZEN_LOCK"

// NewSnackFetcher returns the fetcher used for normal evaluation: the shared
// cache, the given lock file, and frozen mode when GECKO_FROZEN_LOCK is set.
func NewSnackFetcher(lockPath string) *SnackFetcher {
	v := strings.ToLower(os.Getenv(EnvFrozenLock))
	return &SnackFetcher{
		CacheDir: CacheDir(),
		LockPath: lockPath,
		Frozen:   v == "1" || v == "true" || v == "yes",
	}
}

// LockEntry pins one remote source.
type LockEntry struct {
	URL    string `json:"url"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

// LockFile is the content of gecko.lock.
type LockFile struct {
	Version int                  `json:"version"`
	Snacks  map[string]LockEntry `json:"snacks"`
}

// ReadLockFile loads a lock file. A missing file is an empty lock.
func ReadLockFile(path string) (*LockFile, error) {
	lf := &LockFile{Version: 1, Snacks: map[string]LockEntry{}}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return lf, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, lf); err != nil {
		return nil, fmt.Errorf("%s is not a valid lock file: %w", path, err)
	}
	if lf.Version != 1 {
		return nil, fmt.Errorf("%s has lock format version %d; this Gecko understands version 1. Upgrade Gecko", path, lf.Version)
	}
	if lf.Snacks == nil {
		lf.Snacks = map[string]LockEntry{}
	}
	return lf, nil
}

// Sources returns the locked sources in sorted order.
func (lf *LockFile) Sources() []string {
	out := make([]string, 0, len(lf.Snacks))
	for k := range lf.Snacks {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func writeLockFile(path string, lf *LockFile) error {
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gecko.lock-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// LockPathFor returns the lock file that governs a Scute file in dir: the
// one in the nearest enclosing directory that already has a lock file or is
// marked as a project, else dir itself.
func LockPathFor(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	for d := abs; ; {
		if _, err := os.Stat(filepath.Join(d, LockFileName)); err == nil {
			return filepath.Join(d, LockFileName)
		}
		if hasProjectMarker(d) {
			return filepath.Join(d, LockFileName)
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return filepath.Join(abs, LockFileName)
}

// FetchSnack resolves a snack source without pinning. See SnackFetcher.
func FetchSnack(source, callerDir, cacheDir string) ([]byte, *SnackSource, error) {
	return (&SnackFetcher{CacheDir: cacheDir}).Fetch(source, callerDir)
}

// IsRemoteSnackSource reports whether a source is fetched from outside the
// project.
func IsRemoteSnackSource(source string) bool {
	for _, p := range []string{"https://", "http://", "git+", "snack:", "github://", "gitea://"} {
		if strings.HasPrefix(source, p) {
			return true
		}
	}
	return false
}

// EnvSnackRegistry names where `snack:org/name@version` sources resolve: an
// HTTPS base URL or a local directory. There is no default; Gecko contacts
// no registry the user has not configured.
const EnvSnackRegistry = "GECKO_SNACK_REGISTRY"

// Fetch resolves a snack source string to raw .snack file content.
// Sources can be:
//
//	./path/to/module.snack              local file (relative to caller)
//	/abs/path/to/module.snack           local file (absolute)
//	https://host/path/file.snack        any HTTPS URL
//	git+https://host/repo.git//path/file.snack@ref
//	git+ssh://git@host/repo.git//path/file.snack@ref
//	                                    a file in any git repository
//	snack:org/name@version              the registry named by GECKO_SNACK_REGISTRY
func (f *SnackFetcher) Fetch(source, callerDir string) ([]byte, *SnackSource, error) {
	src := &SnackSource{RawURL: source}

	switch {
	case strings.HasPrefix(source, "http://"):
		src.Kind = "https"
		return nil, src, fmt.Errorf(
			"snack source %q uses plain HTTP, which lets anyone on the network replace the code. Use https://", source)

	case strings.HasPrefix(source, "https://"):
		src.Kind = "https"
		data, err := f.fetchRemote(source, src, func() ([]byte, error) { return httpGetSnack(source) })
		return data, src, err

	case strings.HasPrefix(source, "git+"):
		src.Kind = "git"
		spec, err := parseGitSource(source)
		if err != nil {
			return nil, src, err
		}
		data, err := f.fetchRemote(source, src, func() ([]byte, error) { return gitFetchFile(spec) })
		return data, src, err

	case strings.HasPrefix(source, "snack:"):
		src.Kind = "registry"
		get, location, err := registryGetter(source)
		if err != nil {
			return nil, src, err
		}
		src.RawURL = location
		data, err := f.fetchRemote(source, src, get)
		return data, src, err

	case strings.HasPrefix(source, "github://"), strings.HasPrefix(source, "gitea://"):
		src.Kind = "https"
		return nil, src, hostShortcutError(source)

	default:
		src.Kind = "local"
		return fetchLocal(source, callerDir, src)
	}
}

// hostShortcutError explains how to rewrite the removed github:// and
// gitea:// shortcuts. Gecko no longer knows the URL layout of any hosting
// service; every host is reached the same way, by URL.
func hostShortcutError(source string) error {
	scheme, rest, _ := strings.Cut(source, "://")
	ref := "<ref>"
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		ref, rest = rest[at+1:], rest[:at]
	}
	parts := strings.Split(rest, "/")
	hint := ""
	switch {
	case scheme == "gitea" && len(parts) >= 4:
		host, owner, repo, path := parts[0], parts[1], parts[2], strings.Join(parts[3:], "/")
		hint = fmt.Sprintf("git+https://%s/%s/%s.git//%s@%s", host, owner, repo, path, ref)
	case scheme == "github" && len(parts) >= 3:
		owner, repo, path := parts[0], parts[1], strings.Join(parts[2:], "/")
		hint = fmt.Sprintf("git+https://<your-git-host>/%s/%s.git//%s@%s", owner, repo, path, ref)
	}
	msg := fmt.Sprintf("snack source %q uses the %s:// shortcut, which was removed: Gecko does not assume any hosting service.\n"+
		"  Use the file's HTTPS URL, or a git source", source, scheme)
	if hint != "" {
		msg += ":\n    " + hint
	}
	return errors.New(msg)
}

// ─── Local ────────────────────────────────────────────────────────────────────

func fetchLocal(source, callerDir string, src *SnackSource) ([]byte, *SnackSource, error) {
	path := source
	if !filepath.IsAbs(path) {
		path = filepath.Join(callerDir, path)
	}
	// Auto-append .snack if no extension
	if filepath.Ext(path) == "" {
		path += ".snack"
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, src, fmt.Errorf("snack local path %q: %w", source, err)
	}
	src.RawURL = abs
	src.CachePath = abs
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, src, fmt.Errorf("snack local %q not found: %w\n  Tip: check the path relative to your .scute file", source, err)
	}
	return data, src, nil
}

// ─── Remote ───────────────────────────────────────────────────────────────────

func (f *SnackFetcher) fetchRemote(source string, src *SnackSource, get func() ([]byte, error)) ([]byte, error) {
	var lock *LockFile
	if f.LockPath != "" {
		var err error
		if lock, err = ReadLockFile(f.LockPath); err != nil {
			return nil, err
		}
	}

	var pinned *LockEntry
	if lock != nil {
		if e, ok := lock.Snacks[source]; ok {
			pinned = &e
		}
	}

	// A pinned snack is served from the cache when the cached bytes still
	// hash to the pin, so a locked project evaluates without the network.
	if pinned != nil && !f.Update {
		src.SHA256 = pinned.SHA256
		src.CachePath = f.cachePath(pinned.SHA256)
		if data, err := os.ReadFile(src.CachePath); err == nil && hashBytes(data) == pinned.SHA256 {
			return data, nil
		}
	}

	if pinned == nil && f.Frozen && !f.Update {
		return nil, fmt.Errorf(
			"snack %q is not in %s and %s is set, so it will not be fetched.\n"+
				"  Run 'gecko snack add %s' on a workstation, review the snack, and commit %s",
			source, f.LockPath, EnvFrozenLock, source, LockFileName)
	}

	data, err := get()
	if err != nil {
		return nil, fmt.Errorf("snack fetch %q failed: %w", source, err)
	}
	if len(data) > maxSnackBytes {
		return nil, fmt.Errorf("snack %q is larger than the %d KiB limit for a snack", source, maxSnackBytes/1024)
	}
	sum := hashBytes(data)

	if pinned != nil && !f.Update && sum != pinned.SHA256 {
		return nil, fmt.Errorf(
			"snack %q has changed since it was locked.\n"+
				"    locked:  sha256:%s\n"+
				"    fetched: sha256:%s\n"+
				"  The content behind this source is not what %s recorded. If the change is expected, review it and run:\n"+
				"    gecko snack update %s",
			source, pinned.SHA256, sum, f.LockPath, source)
	}

	src.SHA256 = sum
	src.CachePath = f.cachePath(sum)
	// The cache is an optimization; failing to write it is not an error.
	_ = writeCache(src.CachePath, data)

	if lock != nil && (pinned == nil || pinned.SHA256 != sum || pinned.URL != src.RawURL) {
		lock.Snacks[source] = LockEntry{URL: src.RawURL, SHA256: sum, Size: len(data)}
		if err := writeLockFile(f.LockPath, lock); err != nil {
			return nil, fmt.Errorf("cannot record snack %q in %s: %w", source, f.LockPath, err)
		}
		src.Pinned = true
	}
	return data, nil
}

func (f *SnackFetcher) cachePath(sum string) string {
	return filepath.Join(f.CacheDir, sum+".snack")
}

// VerifyCached checks a lock entry against the cache. It returns
// (true, nil) when the cached content matches, (false, nil) when nothing is
// cached, and an error when cached content does not match the lock.
func (f *SnackFetcher) VerifyCached(e LockEntry) (bool, error) {
	data, err := os.ReadFile(f.cachePath(e.SHA256))
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if got := hashBytes(data); got != e.SHA256 {
		return false, fmt.Errorf("cached content is sha256:%s, lock says sha256:%s", got, e.SHA256)
	}
	return true, nil
}

func hashBytes(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// ─── Source forms ─────────────────────────────────────────────────────────────

// gitSource is a file in a git repository.
type gitSource struct {
	Repo string // clone URL
	Path string // file inside the repository
	Ref  string // branch or tag; empty means the default branch
}

// parseGitSource parses git+<clone-url>//<path>[@ref].
func parseGitSource(source string) (gitSource, error) {
	usage := fmt.Errorf("invalid git snack source %q — expected git+<clone-url>//<path/in/repo.snack>[@ref], "+
		"for example git+https://git.example.internal/infra/snacks.git//web.snack@v1.2.0", source)

	rest := strings.TrimPrefix(source, "git+")
	scheme, _, ok := strings.Cut(rest, "://")
	if !ok {
		return gitSource{}, usage
	}
	switch scheme {
	case "https", "ssh", "file":
	case "http", "git":
		return gitSource{}, fmt.Errorf("git snack source %q uses %s://, which is unencrypted. Use https or ssh", source, scheme)
	default:
		return gitSource{}, fmt.Errorf("git snack source %q: unsupported transport %q (use https, ssh or file)", source, scheme)
	}

	// The repository URL ends at the "//" that follows the scheme's own.
	after := rest[len(scheme)+3:]
	sep := strings.Index(after, "//")
	if sep < 0 {
		return gitSource{}, usage
	}
	spec := gitSource{Repo: scheme + "://" + after[:sep], Path: after[sep+2:]}
	if at := strings.LastIndex(spec.Path, "@"); at >= 0 {
		spec.Ref, spec.Path = spec.Path[at+1:], spec.Path[:at]
	}
	if spec.Path == "" || after[:sep] == "" {
		return gitSource{}, usage
	}
	if strings.HasPrefix(spec.Ref, "-") {
		return gitSource{}, fmt.Errorf("git snack source %q: invalid ref %q", source, spec.Ref)
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(spec.Path)))
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return gitSource{}, fmt.Errorf("git snack source %q: path must stay inside the repository", source)
	}
	spec.Path = clean
	if filepath.Ext(spec.Path) == "" {
		spec.Path += ".snack"
	}
	return spec, nil
}

// gitFetchFile reads one file from a git repository using the git program,
// so any host and any authentication git supports works without Gecko
// knowing about it.
func gitFetchFile(spec gitSource) ([]byte, error) {
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, errors.New("git sources need the git program, which was not found on PATH")
	}
	tmp, err := os.MkdirTemp("", "gecko-snack-git-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()

	args := []string{"clone", "--quiet", "--depth", "1", "--no-tags", "--single-branch"}
	if spec.Ref != "" {
		args = append(args, "--branch", spec.Ref)
	}
	args = append(args, "--", spec.Repo, tmp)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitPath, args...)
	// Never stop to ask for credentials: an unattended run must fail instead.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git clone of %s failed: %s", spec.Repo, strings.TrimSpace(string(out)))
	}

	file := filepath.Join(tmp, filepath.FromSlash(spec.Path))
	info, err := os.Lstat(file)
	if err != nil {
		return nil, fmt.Errorf("%s is not in %s", spec.Path, spec.Repo)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s in %s is not a regular file", spec.Path, spec.Repo)
	}
	if info.Size() > maxSnackBytes {
		return nil, fmt.Errorf("%s in %s is larger than the %d KiB limit for a snack", spec.Path, spec.Repo, maxSnackBytes/1024)
	}
	return os.ReadFile(file)
}

// registryGetter resolves snack:org/name@version against the registry named
// by GECKO_SNACK_REGISTRY, which is either an HTTPS base URL or a directory
// laid out as <org>/<name>/<version>.snack.
func registryGetter(source string) (get func() ([]byte, error), location string, err error) {
	base := strings.TrimSpace(os.Getenv(EnvSnackRegistry))
	if base == "" {
		return nil, "", fmt.Errorf("snack source %q needs a registry, and none is configured.\n"+
			"  Set %s to an HTTPS URL or a directory, or use an https:// or git+ source instead", source, EnvSnackRegistry)
	}
	ref := strings.TrimPrefix(source, "snack:")
	version := ""
	if at := strings.LastIndex(ref, "@"); at >= 0 {
		version, ref = ref[at+1:], ref[:at]
	}
	if version == "" {
		return nil, "", fmt.Errorf("snack source %q needs a version, for example %s@v1.0.0", source, source)
	}
	for _, part := range append(strings.Split(ref, "/"), version) {
		if part == "" || part == "." || part == ".." || strings.ContainsAny(part, `\:`) {
			return nil, "", fmt.Errorf("snack source %q is not of the form snack:org/name@version", source)
		}
	}

	if strings.HasPrefix(base, "http://") {
		return nil, "", fmt.Errorf("%s=%s uses plain HTTP; use https:// or a directory", EnvSnackRegistry, base)
	}
	if strings.HasPrefix(base, "https://") {
		u := strings.TrimRight(base, "/") + "/" + ref + "/" + version + ".snack"
		return func() ([]byte, error) { return httpGetSnack(u) }, u, nil
	}
	file := filepath.Join(base, filepath.FromSlash(ref), version+".snack")
	return func() ([]byte, error) { return os.ReadFile(file) }, file, nil
}

// ─── HTTP and cache helpers ───────────────────────────────────────────────────

func httpGetSnack(url string) ([]byte, error) {
	resp, err := snackHTTPClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, url)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxSnackBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxSnackBytes {
		return nil, fmt.Errorf("response from %s is larger than the %d KiB limit for a snack", url, maxSnackBytes/1024)
	}
	return data, nil
}

func writeCache(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".snack-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	cerr := tmp.Close()
	if werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(tmp.Name(), path)
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
	}
	return werr
}

// CacheDir returns the directory downloaded snacks are cached in:
// $GECKO_SNACK_CACHE, else the user cache directory for the platform
// (~/.cache/gecko/snacks, %LocalAppData%\gecko\snacks, ...).
func CacheDir() string {
	if dir := os.Getenv(EnvSnackCache); dir != "" {
		return dir
	}
	if base, err := os.UserCacheDir(); err == nil {
		return filepath.Join(base, "gecko", "snacks")
	}
	return filepath.Join(os.TempDir(), "gecko-snacks")
}
