package gitx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"ee-analytics/internal/redact"
)

// Repo is a handle for one bare clone below DataDir.
//
// Read operations may run concurrently, also while a fetch is in progress.
// EnsureCloned and Fetch for the same repository are serialised within the
// process.
type Repo struct {
	g   *Git
	key string
	dir string
}

// Open returns a handle for the bare repository DataDir/<key>.git; key must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$
// (callers use the stable ADO repository GUID). No I/O happens here.
func (g *Git) Open(key string) (*Repo, error) {
	if !reRepoKey.MatchString(key) {
		return nil, fmt.Errorf("%w: repository key %s", ErrInvalidArgument, quoteArg(key))
	}
	return &Repo{g: g, key: key, dir: filepath.Join(g.dataDir, key+".git")}, nil
}

// Dir returns the absolute path of the bare repository.
func (r *Repo) Dir() string { return r.dir }

// Exists reports whether the bare repository has been created on disk.
func (r *Repo) Exists() bool {
	head, err := os.Stat(filepath.Join(r.dir, "HEAD"))
	if err != nil || !head.Mode().IsRegular() {
		return false
	}
	objects, err := os.Stat(filepath.Join(r.dir, "objects"))
	return err == nil && objects.IsDir()
}

func (r *Repo) errNotCloned() error {
	return fmt.Errorf("gitx: repository %s has not been cloned (call EnsureCloned first)", r.key)
}

// prepare binds a call to this repository. GIT_DIR is set explicitly so that
// git never discovers a different repository by walking up from DataDir.
func (r *Repo) prepare(c call) (call, error) {
	if !r.Exists() {
		return c, r.errNotCloned()
	}
	c.dir, c.gitDir = r.dir, r.dir
	return c, nil
}

func (r *Repo) output(ctx context.Context, c call) ([]byte, error) {
	c, err := r.prepare(c)
	if err != nil {
		return nil, err
	}
	return r.g.output(ctx, c)
}

func (r *Repo) stream(ctx context.Context, c call, consume func(io.Reader) error) error {
	c, err := r.prepare(c)
	if err != nil {
		return err
	}
	return r.g.stream(ctx, c, consume)
}

// EnsureCloned creates the bare repository if needed (`git init --bare`) and sets/updates the `origin` URL.
// The remote must be https://<allowed host>/… without userinfo (strip nothing silently: reject userinfo), or a
// local path/file URL when AllowLocalPaths. No credentials are ever written to the repository config.
//
// Rejected remotes are reported as ErrRemoteNotAllowed before anything is
// created or executed.
func (r *Repo) EnsureCloned(ctx context.Context, remoteURL string) error {
	if _, err := r.g.checkRemote(remoteURL); err != nil {
		return err
	}
	unlock, err := r.g.lock(ctx, r.dir)
	if err != nil {
		return err
	}
	defer unlock()

	if !r.Exists() {
		if err := os.MkdirAll(r.dir, 0o700); err != nil {
			return fmt.Errorf("gitx: create repository directory: %w", err)
		}
		// An empty template keeps sample hooks and info/ files out of the
		// repository. The initial branch never exists here: fetched branches
		// live under refs/remotes/origin/.
		args := []string{"init", "--quiet", "--bare", "--template=", "--initial-branch=main", "--object-format=sha1"}
		if r.g.reftable() {
			args = append(args, "--ref-format=reftable")
		}
		_, err := r.g.output(ctx, call{op: "init", dir: r.g.dataDir, args: append(args, "--end-of-options", r.dir)})
		if err != nil {
			return err
		}
	}

	current, ok, err := r.originURL(ctx)
	if err != nil {
		return err
	}
	if ok && current == remoteURL {
		return nil
	}
	_, err = r.output(ctx, call{op: "config", args: []string{
		"config", "--local", "--replace-all", "remote.origin.url", remoteURL,
	}})
	return err
}

// originURL reads the origin URL from the repository's own config file.
func (r *Repo) originURL(ctx context.Context) (url string, ok bool, err error) {
	out, err := r.output(ctx, call{op: "config", args: []string{"config", "--local", "--get", "remote.origin.url"}})
	if err != nil {
		if exitStatus(err) == 1 { // not set
			return "", false, nil
		}
		return "", false, err
	}
	return strings.TrimSuffix(string(out), "\n"), true, nil
}

// remoteConfig returns the per-process configuration for talking to origin:
// the credential header, if any. The stored URL is validated again, so that
// credentials can only ever travel to a permitted remote, and for HTTPS the
// header is scoped to that host.
func (r *Repo) remoteConfig(ctx context.Context) ([]kv, error) {
	url, ok, err := r.originURL(ctx)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("gitx: repository %s has no origin (call EnsureCloned first)", r.key)
	}
	scope, err := r.g.checkRemote(url)
	if err != nil {
		return nil, err
	}
	if r.g.authHeader == nil {
		return nil, nil
	}
	header, err := r.g.authHeader(ctx)
	if err != nil {
		return nil, redact.Error(fmt.Errorf("gitx: obtain auth header: %w", err))
	}
	header = strings.TrimSpace(header)
	if header == "" {
		return nil, nil
	}
	if err := checkAuthHeader(header); err != nil {
		return nil, err
	}
	registerSecret(header)
	key := "http.extraHeader"
	if scope != "" {
		key = "http." + scope + ".extraHeader"
	}
	return []kv{{key, header}}, nil
}

// Fetch runs `git fetch --prune --no-tags --force origin <refspecs…>`; default refspec
// "+refs/heads/*:refs/remotes/origin/*". Extra refspecs are validated (only +?refs/…:refs/… with safe characters).
// Returns nil for an empty remote (no refs).
//
// The default refspec is always fetched; refspecs are fetched in addition to
// it. Further flags keep the fetch from doing anything else: no submodules, no
// maintenance, no FETCH_HEAD, and --filter=<PartialCloneFilter> or --no-filter.
// The credential header, if any, is only passed to this one process and, for
// an HTTPS remote, only applies to requests to the remote's host.
func (r *Repo) Fetch(ctx context.Context, refspecs ...string) error {
	specs := []string{defaultRefspec}
	for _, spec := range refspecs {
		if err := checkRefspec(spec); err != nil {
			return err
		}
		if !slices.Contains(specs, spec) {
			specs = append(specs, spec)
		}
	}
	unlock, err := r.g.lock(ctx, r.dir)
	if err != nil {
		return err
	}
	defer unlock()

	if err := r.ensureReftable(ctx); err != nil {
		return err
	}
	cfg, err := r.remoteConfig(ctx)
	if err != nil {
		return err
	}
	// With the stall check on, git reports progress (counted as a sign of life, kept out of error texts).
	verbosity := "--quiet"
	if r.g.stall > 0 {
		verbosity = "--progress"
	}
	args := []string{
		"fetch", verbosity, "--prune", "--no-tags", "--force",
		"--no-recurse-submodules", "--no-auto-maintenance", "--no-write-fetch-head",
	}
	if r.g.filter != "" {
		args = append(args, "--filter="+r.g.filter)
	} else {
		args = append(args, "--no-filter")
	}
	args = append(args, "--end-of-options", "origin")
	args = append(args, specs...)
	_, err = r.output(ctx, call{op: "fetch", args: args, cfg: cfg, lazy: true, timeout: r.g.fetchTimeout, fixedTimeout: true,
		stall: r.g.stall, probe: r.packBytes})
	return err
}

// packBytes is the total size of the files in objects/pack: it grows while a fetch downloads.
func (r *Repo) packBytes() int64 {
	entries, err := os.ReadDir(filepath.Join(r.dir, "objects", "pack"))
	if err != nil {
		return -1
	}
	var n int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			n += info.Size()
		}
	}
	return n
}

// ensureReftable converts a clone that keeps one file per ref to a reftable (see Git.reftable). Only local refs
// are rewritten; no object changes and nothing goes over the network. A no-op when git is too old.
func (r *Repo) ensureReftable(ctx context.Context) error {
	if !r.g.reftable() {
		return nil
	}
	out, err := r.output(ctx, call{op: "rev-parse", args: []string{"rev-parse", "--show-ref-format"}})
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(out)) != "files" {
		return nil
	}
	_, err = r.output(ctx, call{op: "refs migrate", args: []string{"refs", "migrate", "--ref-format=reftable"}})
	return err
}

// CleanStaleTemp deletes temporary pack files left behind by fetches that did not finish (git cannot resume a
// fetch, so they are never used again) and that have not been written to for olderThan. A fetch that is still
// running keeps writing its file, so a generous olderThan never touches it. Returns what was removed.
func (r *Repo) CleanStaleTemp(ctx context.Context, olderThan time.Duration) (files int, bytes int64, err error) {
	if !r.Exists() {
		return 0, 0, nil
	}
	unlock, err := r.g.lock(ctx, r.dir)
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	dir := filepath.Join(r.dir, "objects", "pack")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, 0, nil
		}
		return 0, 0, fmt.Errorf("gitx: list pack directory: %w", err)
	}
	cutoff := time.Now().Add(-olderThan)
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "tmp_") {
			continue
		}
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.ModTime().After(cutoff) {
			continue
		}
		if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
			return files, bytes, fmt.Errorf("gitx: remove stale temporary pack: %w", err)
		}
		files++
		bytes += info.Size()
	}
	return files, bytes, nil
}

// ResolveRef resolves a full ref name as seen on the remote (e.g. "refs/heads/main" → local
// "refs/remotes/origin/main") or any local full ref; ok=false when it does not exist.
//
// The returned SHA is the object the ref points at.
func (r *Repo) ResolveRef(ctx context.Context, ref string) (sha string, ok bool, err error) {
	if err := checkRefName(ref, false); err != nil {
		return "", false, err
	}
	candidates := []string{ref}
	if branch, isBranch := strings.CutPrefix(ref, "refs/heads/"); isBranch {
		candidates = []string{"refs/remotes/origin/" + branch, ref}
	}
	refs, err := r.forEachRef(ctx, true, candidates...)
	if err != nil {
		return "", false, err
	}
	for _, name := range candidates {
		if sha, found := refs[name]; found {
			return sha, true, nil
		}
	}
	return "", false, nil
}

// RemoteBranches lists remote branch names ("refs/heads/x" form) with their tip SHAs, sorted by name.
//
// The result is a map and therefore carries no order; sort the keys where
// order matters.
func (r *Repo) RemoteBranches(ctx context.Context) (map[string]string, error) {
	const prefix = "refs/remotes/origin/"
	refs, err := r.forEachRef(ctx, false, prefix)
	if err != nil {
		return nil, err
	}
	branches := make(map[string]string, len(refs))
	for name, sha := range refs {
		if branch, ok := strings.CutPrefix(name, prefix); ok {
			branches["refs/heads/"+branch] = sha
		}
	}
	return branches, nil
}

// forEachRef returns the refs matching the given patterns (an exact name, or a
// prefix ending in '/') with the object each one points at. Symbolic refs such
// as refs/remotes/origin/HEAD are aliases rather than branches; they are only
// included when symrefs is set.
func (r *Repo) forEachRef(ctx context.Context, symrefs bool, patterns ...string) (map[string]string, error) {
	args := []string{"for-each-ref", "--format=%(objectname) %(refname) %(symref)", "--end-of-options"}
	out, err := r.output(ctx, call{op: "for-each-ref", args: append(args, patterns...)})
	if err != nil {
		return nil, err
	}
	refs := make(map[string]string)
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		f := strings.SplitN(line, " ", 3)
		if len(f) != 3 || !isSHA(f[0]) {
			return nil, fmt.Errorf("gitx: git for-each-ref: unexpected output line %s", quoteArg(line))
		}
		if f[2] != "" && !symrefs {
			continue
		}
		refs[f[1]] = f[0]
	}
	return refs, nil
}

// objectTypes returns, for each object ID, its type ("commit", "tree", "blob",
// "tag") or "missing". It never fetches: only the local object store counts.
func (r *Repo) objectTypes(ctx context.Context, shas ...string) ([]string, error) {
	out, err := r.output(ctx, call{
		op:    "cat-file",
		args:  []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		stdin: strings.Join(shas, "\n") + "\n",
	})
	if err != nil {
		return nil, err
	}
	lines := strings.Split(strings.TrimSuffix(string(out), "\n"), "\n")
	if len(lines) != len(shas) {
		return nil, fmt.Errorf("gitx: git cat-file: expected %d answers, got %d", len(shas), len(lines))
	}
	types := make([]string, len(shas))
	for i, line := range lines {
		name, typ, ok := strings.Cut(line, " ")
		if !ok || name != shas[i] {
			return nil, fmt.Errorf("gitx: git cat-file: unexpected output line %s", quoteArg(line))
		}
		types[i] = typ
	}
	return types, nil
}

// unavailable returns ErrCommitUnavailable (wrapped) when one of the objects
// is absent from the local object store or, with commitsOnly, is not a commit.
func (r *Repo) unavailable(ctx context.Context, commitsOnly bool, shas ...string) error {
	types, err := r.objectTypes(ctx, shas...)
	if err != nil {
		return err
	}
	for i, typ := range types {
		switch {
		case typ == "missing":
			return fmt.Errorf("%w: %s", ErrCommitUnavailable, shas[i])
		case commitsOnly && typ != "commit":
			return fmt.Errorf("%w: %s is a %s, not a commit", ErrCommitUnavailable, shas[i], typ)
		}
	}
	return nil
}

// explain turns a failed git invocation into ErrCommitUnavailable when the
// reason is an object that is not in the local clone; otherwise err is
// returned as it is.
func (r *Repo) explain(ctx context.Context, err error, commitsOnly bool, shas ...string) error {
	if exitStatus(err) <= 0 {
		return err // did not run to completion: cancelled, timed out, not startable
	}
	if uerr := r.unavailable(ctx, commitsOnly, shas...); errors.Is(uerr, ErrCommitUnavailable) {
		return uerr
	}
	return err
}

// HasCommit reports whether sha is a commit in the local object store. It says
// nothing about reachability: a commit that was force-pushed away stays
// present, because the clone is never garbage-collected.
func (r *Repo) HasCommit(ctx context.Context, sha string) (bool, error) {
	if err := checkSHA("commit", sha); err != nil {
		return false, err
	}
	types, err := r.objectTypes(ctx, sha)
	if err != nil {
		return false, err
	}
	return types[0] == "commit", nil
}

// IsAncestor reports whether ancestor is reachable from descendant (a commit
// is its own ancestor). ErrCommitUnavailable (wrapped) is returned when either
// commit is missing locally.
func (r *Repo) IsAncestor(ctx context.Context, ancestor, descendant string) (bool, error) {
	if err := checkSHA("ancestor", ancestor); err != nil {
		return false, err
	}
	if err := checkSHA("descendant", descendant); err != nil {
		return false, err
	}
	_, err := r.output(ctx, call{op: "merge-base", args: []string{
		"merge-base", "--is-ancestor", "--end-of-options", ancestor, descendant,
	}})
	switch {
	case err == nil:
		return true, nil
	case exitStatus(err) == 1:
		return false, nil
	default:
		return false, r.explain(ctx, err, true, ancestor, descendant)
	}
}

// MergeBase returns a best common ancestor of a and b; ok=false when the two
// commits share no history. ErrCommitUnavailable (wrapped) is returned when
// either commit is missing locally.
func (r *Repo) MergeBase(ctx context.Context, a, b string) (sha string, ok bool, err error) {
	if err := checkSHA("commit", a); err != nil {
		return "", false, err
	}
	if err := checkSHA("commit", b); err != nil {
		return "", false, err
	}
	out, err := r.output(ctx, call{op: "merge-base", args: []string{"merge-base", "--end-of-options", a, b}})
	switch {
	case err == nil:
		base, _, _ := strings.Cut(string(out), "\n")
		if !isSHA(base) {
			return "", false, fmt.Errorf("gitx: git merge-base: unexpected output %s", quoteArg(base))
		}
		return base, true, nil
	case exitStatus(err) == 1:
		return "", false, nil
	default:
		return "", false, r.explain(ctx, err, true, a, b)
	}
}
