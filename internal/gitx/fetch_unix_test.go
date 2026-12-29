//go:build unix

package gitx

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fetch that shows no sign of life is stopped after the stall timeout, long before its overall limit, and
// the error says so. Progress meters are not quoted in the error.
func TestFetchWithoutProgressIsStoppedAsStalled(t *testing.T) {
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")
	rec := newRecorder(t, `case "$1" in fetch)
	printf 'Receiving objects:  10%% (1/10)\r' >&2
	sleep 300
	exit 0;;
esac`)
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.FetchTimeout = 2 * time.Minute
		o.FetchStallTimeout = time.Second
	})
	r := openRepo(t, g)
	if err := r.EnsureCloned(t.Context(), f.dir); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	err := r.Fetch(t.Context())
	if !errors.Is(err, ErrStalled) {
		t.Fatalf("Fetch: err = %v, want ErrStalled", err)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("a stalled fetch was stopped only after %s", elapsed)
	}
	if !strings.Contains(err.Error(), "git fetch") || !strings.Contains(err.Error(), "no progress for 1s") {
		t.Errorf("error does not say what stalled: %v", err)
	}
	if strings.Contains(err.Error(), "Receiving objects") {
		t.Errorf("progress meter leaked into the error: %v", err)
	}
}

// A slow fetch that keeps reporting progress runs past the stall timeout and succeeds: only silence counts.
func TestSlowFetchWithProgressIsNotStopped(t *testing.T) {
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")
	rec := newRecorder(t, `case "$1" in fetch)
	i=0
	while [ $i -lt 12 ]; do printf 'Receiving objects:  %d%% (1/10)\r' $i >&2; sleep 0.25; i=$((i+1)); done
	;;
esac`)
	g := newGit(t, func(o *Options) {
		o.GitPath = rec.path
		o.FetchStallTimeout = time.Second
	})
	r := cloneOf(t, g, f) // three seconds of progress, then the real fetch
	if _, ok, err := r.ResolveRef(t.Context(), "refs/heads/main"); err != nil || !ok {
		t.Fatalf("branch not fetched after a slow fetch: ok=%v err=%v", ok, err)
	}
}

// Temporary packs of fetches that did not finish are removed once they have not been written to for a while;
// a fresh one (a fetch may still be writing it) and real packs are kept.
func TestCleanStaleTempRemovesOnlyOldTemporaryPacks(t *testing.T) {
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")
	r := cloneOf(t, newGit(t, nil), f)
	dir := filepath.Join(r.Dir(), "objects", "pack")
	old := time.Now().Add(-2 * time.Hour)
	for name, size := range map[string]int{"tmp_pack_old1": 1000, "tmp_idx_old2": 10, "tmp_pack_fresh": 50} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, make([]byte, size), 0o600); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(name, "old") {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	before := r.packBytes()
	files, bytes, err := r.CleanStaleTemp(t.Context(), 30*time.Minute)
	if err != nil || files != 2 || bytes != 1010 {
		t.Fatalf("CleanStaleTemp = %d files, %d bytes, %v; want 2, 1010", files, bytes, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "tmp_pack_fresh")); err != nil {
		t.Fatal("a temporary pack that may still be written was removed")
	}
	if got := r.packBytes(); got != before-1010 {
		t.Fatalf("pack directory shrank by %d, want 1010 (real packs must be kept)", before-got)
	}
	if _, ok, err := r.ResolveRef(t.Context(), "refs/heads/main"); err != nil || !ok {
		t.Fatalf("clone damaged by the clean-up: ok=%v err=%v", ok, err)
	}
}

// Branch names that differ only in case ("Test" and "test/…") are distinct on the server but collide as loose
// ref files on a case-insensitive file system. Clones keep their refs in a reftable, and an existing clone with
// loose ref files is converted on its next fetch.
func TestCaseCollidingBranchesAndReftableMigration(t *testing.T) {
	probe := newGit(t, nil)
	if !probe.reftable() {
		t.Skipf("git %s has no reftable migration", probe.Version())
	}
	f := newFixtureDir(t)
	f.git("init", "--quiet", "--initial-branch=main", "--ref-format=reftable", ".") // the "server" side
	f.write("f.txt", "1\n")
	tip := f.commit("c1")
	f.git("branch", "Test")
	f.git("branch", "test/Veracode_R177")

	format := func(r *Repo) string {
		t.Helper()
		out, err := r.output(t.Context(), call{op: "rev-parse", args: []string{"rev-parse", "--show-ref-format"}})
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	check := func(r *Repo) {
		t.Helper()
		branches, err := r.RemoteBranches(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range []string{"refs/heads/main", "refs/heads/Test", "refs/heads/test/Veracode_R177"} {
			if branches[b] != tip {
				t.Fatalf("branch %s = %q, want %s; all: %v", b, branches[b], tip, branches)
			}
		}
	}

	// A new clone.
	r := cloneOf(t, newGit(t, nil), f)
	if got := format(r); got != "reftable" {
		t.Fatalf("new clone ref format = %s, want reftable", got)
	}
	check(r)

	// A clone created earlier with loose ref files.
	g := newGit(t, nil)
	old := openRepo(t, g)
	if out, err := f.run(nil, "", "init", "--quiet", "--bare", "--ref-format=files", old.Dir()); err != nil {
		t.Fatalf("init files clone: %v %s", err, out)
	}
	if got := format(old); got != "files" {
		t.Fatalf("setup: %s", got)
	}
	if err := old.EnsureCloned(t.Context(), f.dir); err != nil {
		t.Fatal(err)
	}
	fetch(t, old)
	if got := format(old); got != "reftable" {
		t.Fatalf("existing clone not converted: %s", got)
	}
	check(old)
}
