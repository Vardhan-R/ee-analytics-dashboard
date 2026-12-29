package gitx

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"ee-analytics/internal/redact"
)

func fakeGit(t testing.TB, script string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestNew(t *testing.T) {
	t.Parallel()

	t.Run("prepares DataDir and reports the version", func(t *testing.T) {
		dataDir := filepath.Join(t.TempDir(), "nested", "data")
		g, err := New(Options{DataDir: dataDir})
		if err != nil {
			t.Fatal(err)
		}
		for _, dir := range []string{dataDir, filepath.Join(dataDir, ".home")} {
			st, err := os.Stat(dir)
			if err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 {
				t.Errorf("%s: %v, %v; want a directory with mode 0700", dir, st, err)
			}
		}
		if !regexp.MustCompile(`^\d+\.\d+(\.\S+)?$`).MatchString(g.Version()) {
			t.Errorf("Version() = %q", g.Version())
		}
		f := newFixtureDir(t)
		if reported := f.git("version"); !strings.HasPrefix(reported, "git version "+g.Version()) {
			t.Errorf("Version() = %q, git says %q", g.Version(), reported)
		}
	})

	bad := map[string]Options{
		"no DataDir":             {},
		"negative timeout":       {DataDir: t.TempDir(), Timeout: -time.Second},
		"filter with an option":  {DataDir: t.TempDir(), PartialCloneFilter: "--upload-pack=x"},
		"filter that reads blob": {DataDir: t.TempDir(), PartialCloneFilter: "sparse:oid=HEAD:spec"},
		"filter without trees":   {DataDir: t.TempDir(), PartialCloneFilter: "tree:0"},
		"host with scheme":       {DataDir: t.TempDir(), AllowedHosts: []string{"https://dev.azure.com"}},
		"host with path":         {DataDir: t.TempDir(), AllowedHosts: []string{"dev.azure.com/org"}},
		"host with userinfo":     {DataDir: t.TempDir(), AllowedHosts: []string{"user@dev.azure.com"}},
	}
	for name, opts := range bad {
		t.Run(name, func(t *testing.T) {
			if _, err := New(opts); !errors.Is(err, ErrInvalidArgument) {
				t.Errorf("err = %v, want ErrInvalidArgument", err)
			}
		})
	}

	t.Run("missing binary", func(t *testing.T) {
		if _, err := New(Options{DataDir: t.TempDir(), GitPath: filepath.Join(t.TempDir(), "no-such-git")}); err == nil {
			t.Error("no error for a git binary that does not exist")
		}
	})
	t.Run("git too old for GIT_CONFIG_COUNT", func(t *testing.T) {
		_, err := New(Options{DataDir: t.TempDir(), GitPath: fakeGit(t, `echo "git version 2.30.9"`)})
		if err == nil || !strings.Contains(err.Error(), "too old") {
			t.Errorf("err = %v, want a version complaint", err)
		}
	})
	t.Run("oldest supported and vendor versions", func(t *testing.T) {
		for _, banner := range []string{"git version 2.31.0", "git version 2.45.1.windows.1", "git version 3.0.0-rc1 (Apple Git-200)"} {
			g, err := New(Options{DataDir: t.TempDir(), GitPath: fakeGit(t, `echo "`+banner+`"`)})
			if err != nil {
				t.Errorf("%s: %v", banner, err)
				continue
			}
			if want := strings.Fields(banner)[2]; g.Version() != want {
				t.Errorf("%s: Version() = %q, want %q", banner, g.Version(), want)
			}
		}
	})
	t.Run("not git at all", func(t *testing.T) {
		if _, err := New(Options{DataDir: t.TempDir(), GitPath: fakeGit(t, `echo "hello"`)}); err == nil {
			t.Error("no error for a binary that is not git")
		}
	})
	t.Run("git that fails", func(t *testing.T) {
		if _, err := New(Options{DataDir: t.TempDir(), GitPath: fakeGit(t, `echo broken >&2; exit 3`)}); err == nil {
			t.Error("no error for a failing binary")
		}
	})
}

// Not parallel: changes the working directory.
func TestNewWithRelativePaths(t *testing.T) {
	f := newFixture(t)
	f.write("f.txt", "1\n")
	head := f.commit("c1")

	t.Chdir(t.TempDir())
	launcher := "#!/bin/sh\nexec '" + realGit(t) + "' \"$@\"\n"
	if err := os.WriteFile("git-here", []byte(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{DataDir: "data", GitPath: "./git-here", AllowLocalPaths: true})
	if err != nil {
		t.Fatal(err)
	}
	// git runs with the repository as its working directory, so neither
	// path may stay relative.
	r := cloneOf(t, g, f)
	if !filepath.IsAbs(r.Dir()) || filepath.Base(r.Dir()) != testKey+".git" {
		t.Errorf("Dir() = %q", r.Dir())
	}
	wantDiff(t, diffTrees(t, r, "", head), 1, 0, FileStat{Path: "f.txt", ChangeType: "A", Added: 1})
}

func TestOperationsNeedAClone(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	g := newGit(t, nil)
	r := openRepo(t, g)
	if r.Exists() {
		t.Fatal("Exists() before EnsureCloned")
	}
	if want := filepath.Join(g.dataDir, testKey+".git"); r.Dir() != want {
		t.Errorf("Dir() = %q, want %q", r.Dir(), want)
	}
	if exists(r.Dir()) {
		t.Error("Open touched the disk")
	}
	head := strings.Repeat("a", 40)
	calls := map[string]func() error{
		"Fetch":          func() error { return r.Fetch(ctx) },
		"ResolveRef":     func() error { _, _, err := r.ResolveRef(ctx, "refs/heads/main"); return err },
		"RemoteBranches": func() error { _, err := r.RemoteBranches(ctx); return err },
		"HasCommit":      func() error { _, err := r.HasCommit(ctx, head); return err },
		"IsAncestor":     func() error { _, err := r.IsAncestor(ctx, head, head); return err },
		"MergeBase":      func() error { _, _, err := r.MergeBase(ctx, head, head); return err },
		"GetCommit":      func() error { _, err := r.GetCommit(ctx, head); return err },
		"DiffTrees":      func() error { _, err := r.DiffTrees(ctx, "", head); return err },
		"Log":            func() error { return r.Log(ctx, head, nil, func([]Commit) error { return nil }) },
	}
	for name, call := range calls {
		err := call()
		if err == nil || !strings.Contains(err.Error(), "EnsureCloned") {
			t.Errorf("%s on a repository that was never cloned: err = %v", name, err)
		}
		if errors.Is(err, ErrCommitUnavailable) || errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s: misleading error class: %v", name, err)
		}
	}
	if exists(r.Dir()) {
		t.Error("a failed operation created the repository directory")
	}
}

func TestEmptyRemote(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newBareFixture(t)
	r := cloneOf(t, newGit(t, nil), f) // EnsureCloned + Fetch must succeed
	if !r.Exists() {
		t.Fatal("Exists() = false after EnsureCloned")
	}
	fetch(t, r)

	branches, err := r.RemoteBranches(ctx)
	if err != nil || branches == nil || len(branches) != 0 {
		t.Errorf("RemoteBranches = %#v, %v; want an empty map", branches, err)
	}
	for _, ref := range []string{"refs/heads/main", "refs/remotes/origin/main", "refs/remotes/origin/HEAD"} {
		if sha, ok, err := r.ResolveRef(ctx, ref); err != nil || ok {
			t.Errorf("ResolveRef(%s) = %q, %v, %v; want not found", ref, sha, ok, err)
		}
	}
	if has, err := r.HasCommit(ctx, absentSHA); err != nil || has {
		t.Errorf("HasCommit = %v, %v", has, err)
	}

	// The first push to the remote shows up with the next fetch.
	work := newFixture(t)
	work.write("f.txt", "1\n")
	first := work.commit("first")
	work.git("push", "--quiet", f.dir, "main")
	fetch(t, r)
	if sha, ok := resolve(t, r, "refs/heads/main"); !ok || sha != first {
		t.Errorf("main = %s, %v; want %s", sha, ok, first)
	}
	wantDiff(t, diffTrees(t, r, "", first), 1, 0, FileStat{Path: "f.txt", ChangeType: "A", Added: 1})
}

// snapshot is everything in a repository directory that a no-op must leave
// alone: the config file itself (same inode, same bytes) and all refs.
type snapshot struct {
	config     []byte
	configFile os.FileInfo
	refs       string
	objects    []string
}

func snap(t testing.TB, r *Repo) snapshot {
	t.Helper()
	path := filepath.Join(r.Dir(), "config")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	refs, err := plainGit(t, r.Dir(), "for-each-ref")
	if err != nil {
		t.Fatal(err)
	}
	var objects []string
	err = filepath.WalkDir(filepath.Join(r.Dir(), "objects"), func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			objects = append(objects, path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snapshot{config: data, configFile: info, refs: refs, objects: objects}
}

func (s snapshot) same(o snapshot) error {
	switch {
	case string(s.config) != string(o.config):
		return fmt.Errorf("config changed:\n%s\n---\n%s", s.config, o.config)
	case !os.SameFile(s.configFile, o.configFile):
		return errors.New("config was rewritten")
	case s.refs != o.refs:
		return fmt.Errorf("refs changed:\n%s\n---\n%s", s.refs, o.refs)
	case !slices.Equal(s.objects, o.objects):
		return fmt.Errorf("object files changed: %d -> %d", len(s.objects), len(o.objects))
	}
	return nil
}

func TestEnsureClonedAndFetchAreIdempotent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	first := f.commit("c1")
	f.git("branch", "old-only")

	g := newGit(t, nil)
	r := cloneOf(t, g, f)
	before := snap(t, r)
	if strings.Count(string(before.config), "url = ") != 1 || !strings.Contains(string(before.config), "url = "+f.dir+"\n") {
		t.Fatalf("unexpected config after the first clone:\n%s", before.config)
	}

	for i := 0; i < 2; i++ {
		if err := r.EnsureCloned(ctx, f.dir); err != nil {
			t.Fatalf("repeated EnsureCloned: %v", err)
		}
		fetch(t, r)
		if err := before.same(snap(t, r)); err != nil {
			t.Fatalf("repetition %d was not a no-op: %v", i+1, err)
		}
	}
	// A second handle for the same key sees the same repository.
	again := openRepo(t, g)
	if err := again.EnsureCloned(ctx, f.dir); err != nil {
		t.Fatal(err)
	}
	if err := before.same(snap(t, again)); err != nil {
		t.Fatalf("second handle: %v", err)
	}

	t.Run("changing the URL repoints origin", func(t *testing.T) {
		other := newFixture(t)
		other.write("g.txt", "1\n2\n")
		second := other.commit("other history")
		other.git("branch", "new-only")

		if err := r.EnsureCloned(ctx, other.dir); err != nil {
			t.Fatal(err)
		}
		if got, err := plainGit(t, r.Dir(), "config", "--get-all", "remote.origin.url"); err != nil || got != other.dir {
			t.Fatalf("origin = %q, %v; want exactly %q", got, err, other.dir)
		}
		// Until the next fetch the refs are those of the old remote.
		if sha, _ := resolve(t, r, "refs/heads/main"); sha != first {
			t.Errorf("main = %s before fetching the new remote, want %s", sha, first)
		}
		fetch(t, r)
		branches, err := r.RemoteBranches(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]string{"refs/heads/main": second, "refs/heads/new-only": second}; !maps.Equal(branches, want) {
			t.Errorf("RemoteBranches = %v, want %v", branches, want)
		}
		if has, err := r.HasCommit(ctx, first); err != nil || !has {
			t.Errorf("history of the previous remote is gone: %v, %v", has, err)
		}
	})
}

// Readers do not disturb each other, nor does a fetch that moves refs under
// them. Run with -race.
func TestConcurrentReadsDuringFetch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", text(lines("l", 1, 10)))
	base := f.commit("c1")
	f.write("f.txt", text(lines("l", 1, 14)))
	head := f.commit("c2")
	r := cloneOf(t, newGit(t, nil), f)

	var wg sync.WaitGroup
	errs := make(chan error, 256)
	check := func(what string, err error, ok bool) {
		if err != nil || !ok {
			select {
			case errs <- fmt.Errorf("%s: unexpected result (err = %v)", what, err):
			default:
			}
		}
	}
	for w := 0; w < 6; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 5; i++ {
				st, err := r.DiffTrees(ctx, base, head)
				check("DiffTrees", err, err == nil && st.Added == 4 && st.Removed == 0)
				n := 0
				err = r.Log(ctx, head, nil, func(b []Commit) error { n += len(b); return nil })
				check("Log", err, n == 2)
				c, err := r.GetCommit(ctx, head)
				check("GetCommit", err, err == nil && len(c.Parents) == 1 && c.Parents[0] == base)
				has, err := r.HasCommit(ctx, base)
				check("HasCommit", err, has)
				is, err := r.IsAncestor(ctx, base, head)
				check("IsAncestor", err, is)
				mb, ok, err := r.MergeBase(ctx, base, head)
				check("MergeBase", err, ok && mb == base)
				_, ok, err = r.ResolveRef(ctx, "refs/heads/main")
				check("ResolveRef", err, ok)
				branches, err := r.RemoteBranches(ctx)
				check("RemoteBranches", err, len(branches) >= 1)
			}
		}()
	}
	// Meanwhile new commits arrive and are fetched. Two handles fetching the
	// same repository at once take turns.
	other := openRepo(t, r.g)
	for i := 0; i < 4; i++ {
		f.write("g.txt", strings.Repeat("x\n", i+1))
		f.commit(fmt.Sprintf("later %d", i))
		var fetches sync.WaitGroup
		for _, h := range []*Repo{r, other} {
			fetches.Add(1)
			go func() {
				defer fetches.Done()
				check("Fetch", h.Fetch(ctx), true)
			}()
		}
		fetches.Wait()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if sha, _ := resolve(t, r, "refs/heads/main"); sha != f.rev("HEAD") {
		t.Errorf("main = %s after the last fetch, want %s", sha, f.rev("HEAD"))
	}
}

// With a blob filter the clone lacks large blobs. A diff that needs one
// fetches it on demand, with credentials; everything else stays local.
func TestPartialCloneFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.git("config", "uploadpack.allowFilter", "true")
	f.git("config", "uploadpack.allowAnySHA1InWant", "true")

	big := lines("big", 1, 400) // well over the 1 KiB limit below
	f.write("big.txt", text(big))
	f.write("small.txt", "1\n")
	base := f.commit("c1")
	f.write("small.txt", "1\n2\n")
	smallOnly := f.commit("c2: small file only")
	big = append(big[:395], append([]string{"changed"}, lines("more", 1, 11)...)...)
	f.write("big.txt", text(big))
	head := f.commit("c3: last five lines replaced by twelve")
	bigBlob := f.rev(head + ":big.txt")

	var asked atomic.Int32
	g := newGit(t, func(o *Options) {
		o.PartialCloneFilter = "blob:limit=1k"
		o.AuthHeader = func(context.Context) (string, error) {
			asked.Add(1)
			return testHeader, nil
		}
	})
	r := cloneOf(t, g, f)
	if n := asked.Load(); n != 1 {
		t.Fatalf("AuthHeader calls after the fetch = %d, want 1", n)
	}
	if types, err := r.objectTypes(ctx, bigBlob); err != nil || types[0] != "missing" {
		t.Fatalf("large blob after a filtered fetch: %v, %v; want missing (is the filter in effect?)", types, err)
	}

	// No large blob involved: nothing is fetched, no credential is requested.
	wantDiff(t, diffTrees(t, r, base, smallOnly), 1, 0, FileStat{Path: "small.txt", ChangeType: "M", Added: 1})
	if has, err := r.HasCommit(ctx, absentSHA); err != nil || has {
		t.Errorf("HasCommit(absent) = %v, %v; an absent object must not be looked up remotely", has, err)
	}
	if n := asked.Load(); n != 1 {
		t.Errorf("AuthHeader calls = %d; purely local work asked for credentials", n)
	}

	// The large blob is needed now.
	wantDiff(t, diffTrees(t, r, smallOnly, head), 12, 5, FileStat{Path: "big.txt", ChangeType: "M", Added: 12, Removed: 5})
	if n := asked.Load(); n != 2 {
		t.Errorf("AuthHeader calls = %d, want 2 (fetch, then the on-demand blob fetch)", n)
	}
	if types, err := r.objectTypes(ctx, bigBlob); err != nil || types[0] != "blob" {
		t.Errorf("large blob after the diff: %v, %v; want blob", types, err)
	}
	// Second time round it is local.
	wantDiff(t, diffTrees(t, r, smallOnly, head), 12, 5, FileStat{Path: "big.txt", ChangeType: "M", Added: 12, Removed: 5})
	if n := asked.Load(); n != 2 {
		t.Errorf("AuthHeader calls = %d; a blob that is present was fetched again", n)
	}
	if _, err := r.DiffTrees(ctx, absentSHA, head); !errors.Is(err, ErrCommitUnavailable) {
		t.Errorf("absent commit in a partial clone: err = %v, want ErrCommitUnavailable", err)
	}
}

func TestCancelledContext(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	head := f.commit("c1")
	r := cloneOf(t, newGit(t, nil), f)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := r.DiffTrees(ctx, "", head); !errors.Is(err, context.Canceled) {
		t.Errorf("DiffTrees: err = %v, want context.Canceled", err)
	}
	if err := r.Fetch(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Fetch: err = %v, want context.Canceled", err)
	}
	if err := r.Log(ctx, head, nil, func([]Commit) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("Log: err = %v, want context.Canceled", err)
	}
}

func TestStderrInErrors(t *testing.T) {
	t.Parallel()
	const secret = "ZXhhbXBsZS1zZWNyZXQtZm9yLXN0ZGVycg"
	redact.Register(secret)
	scrub := func(text string, limit int) string {
		b := &capBuffer{limit: limit}
		b.Write([]byte(text))
		return b.scrubbed()
	}

	t.Run("short output is kept on one line", func(t *testing.T) {
		got := scrub("fatal: bad object\nhint: \x1b[31mred\x1b[0m\tthing\r\n", maxStderrCapture)
		if want := "fatal: bad object hint: ?[31mred?[0m thing"; got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	})
	t.Run("long output is cut", func(t *testing.T) {
		got := scrub(strings.Repeat("0123456789", 200), maxStderrCapture)
		if len(got) != maxStderrInError+3 || !strings.HasSuffix(got, "...") {
			t.Errorf("len = %d: %q", len(got), got)
		}
	})
	t.Run("a secret across the cut is masked whole", func(t *testing.T) {
		// The secret starts shortly before the 500-byte cut.
		got := scrub(strings.Repeat("x", maxStderrInError-8)+" "+secret+" tail", maxStderrCapture)
		if strings.Contains(got, secret[:6]) {
			t.Errorf("partial secret in %q", got[len(got)-40:])
		}
	})
	t.Run("a secret cut by the capture limit is dropped", func(t *testing.T) {
		text := "fatal: first line\nremote: token " + secret + " rejected\n"
		limit := strings.Index(text, secret) + len(secret)/2
		got := scrub(text, limit)
		if strings.Contains(got, secret[:6]) || got != "fatal: first line" {
			t.Errorf("got %q, want only the complete first line", got)
		}
		if got := scrub(secret, len(secret)/2); got != "" {
			t.Errorf("got %q, want nothing for a single cut line", got)
		}
	})
	t.Run("multibyte text is cut at a rune", func(t *testing.T) {
		// The cut falls between the two bytes of a rune.
		got := scrub("a"+strings.Repeat("é", 400), maxStderrCapture)
		if !utf8.ValidString(got) || !strings.HasSuffix(got, "é...") {
			t.Errorf("broken rune at the cut: %q", got[len(got)-10:])
		}
	})
}
