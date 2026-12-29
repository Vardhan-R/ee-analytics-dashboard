package gitx

import (
	"bytes"
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// The tests drive the real git binary against throw-away repositories below
// t.TempDir(). A fixture plays the remote: it has a work tree and is only
// ever touched by the helpers in this file. The code under test sees nothing
// but the bare clone it fetched from that fixture.

func realGit(t testing.TB) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("these tests need the git binary: %v", err)
	}
	return p
}

// fixtureEpoch is the commit time of the first fixture commit; every further
// commit is one minute later.
var fixtureEpoch = time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)

type fixture struct {
	t     testing.TB
	dir   string
	home  string
	clock time.Time
}

func newFixture(t testing.TB) *fixture {
	t.Helper()
	f := newFixtureDir(t)
	f.git("init", "--quiet", "--initial-branch=main", ".")
	return f
}

// newBareFixture is a remote without any commit or ref.
func newBareFixture(t testing.TB) *fixture {
	t.Helper()
	f := newFixtureDir(t)
	f.git("init", "--quiet", "--bare", "--initial-branch=main", ".")
	return f
}

func newFixtureDir(t testing.TB) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, dir: filepath.Join(root, "remote"), home: filepath.Join(root, "home"), clock: fixtureEpoch}
	for _, d := range []string{f.dir, f.home} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// env is the environment of fixture commands: isolated from the developer's
// git configuration, with a fixed identity and the fixture clock as date.
func (f *fixture) env(extra ...string) []string {
	date := fmt.Sprintf("%d +0000", f.clock.Unix())
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + f.home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"LC_ALL=C",
		"GIT_AUTHOR_NAME=Fixture Author",
		"GIT_AUTHOR_EMAIL=author@example.com",
		"GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=Fixture Committer",
		"GIT_COMMITTER_EMAIL=committer@example.com",
		"GIT_COMMITTER_DATE=" + date,
	}
	return append(env, extra...) // later entries win
}

func (f *fixture) run(extraEnv []string, stdin string, args ...string) (string, error) {
	cmd := exec.Command(realGit(f.t), args...)
	cmd.Dir = f.dir
	cmd.Env = f.env(extraEnv...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("fixture: git %s: %v\n%s", strings.Join(args, " "), err, stderr.String())
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	out, err := f.run(nil, "", args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) gitEnv(extraEnv []string, args ...string) string {
	f.t.Helper()
	out, err := f.run(extraEnv, "", args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) gitStdin(stdin string, args ...string) string {
	f.t.Helper()
	out, err := f.run(nil, stdin, args...)
	if err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *fixture) write(path, content string) { f.t.Helper(); f.writeBytes(path, []byte(content)) }

func (f *fixture) writeBytes(path string, content []byte) {
	f.t.Helper()
	full := filepath.Join(f.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(full, content, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) remove(path string) {
	f.t.Helper()
	if err := os.Remove(filepath.Join(f.dir, path)); err != nil {
		f.t.Fatal(err)
	}
}

// commit stages the whole work tree and commits it (also when nothing
// changed), one minute after the previous commit.
func (f *fixture) commit(msg string, extraEnv ...string) string {
	f.t.Helper()
	f.git("add", "-A")
	return f.commitIndex(msg, extraEnv...)
}

// commitIndex commits what is staged, for entries that have no work-tree
// counterpart (submodule pointers).
func (f *fixture) commitIndex(msg string, extraEnv ...string) string {
	f.t.Helper()
	f.clock = f.clock.Add(time.Minute)
	f.gitEnv(extraEnv, "commit", "--quiet", "--allow-empty", "-m", msg)
	return f.rev("HEAD")
}

func (f *fixture) rev(spec string) string {
	f.t.Helper()
	return f.git("rev-parse", "--verify", spec)
}

func (f *fixture) checkout(args ...string) {
	f.t.Helper()
	f.git(append([]string{"checkout", "--quiet"}, args...)...)
}

// lines returns "<prefix> <from>" … "<prefix> <to>".
func lines(prefix string, from, to int) []string {
	out := make([]string, 0, to-from+1)
	for i := from; i <= to; i++ {
		out = append(out, fmt.Sprintf("%s %d", prefix, i))
	}
	return out
}

// text joins lines into file content with a trailing newline.
func text(lines []string) string { return strings.Join(lines, "\n") + "\n" }

func newGit(t testing.TB, mod func(*Options)) *Git {
	t.Helper()
	opts := Options{DataDir: filepath.Join(t.TempDir(), "data"), AllowLocalPaths: true}
	if mod != nil {
		mod(&opts)
	}
	g, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return g
}

// testKey looks like the ADO repository GUID that callers use as key.
const testKey = "0f8fad5b-d9cb-469f-a165-70867728950e"

// absentSHA is well formed and exists in no fixture.
const absentSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

func openRepo(t testing.TB, g *Git) *Repo {
	t.Helper()
	r, err := g.Open(testKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return r
}

// cloneOf creates the bare clone of a fixture and fetches it.
func cloneOf(t testing.TB, g *Git, f *fixture) *Repo {
	t.Helper()
	r := openRepo(t, g)
	if err := r.EnsureCloned(t.Context(), f.dir); err != nil {
		t.Fatalf("EnsureCloned: %v", err)
	}
	fetch(t, r)
	return r
}

func fetch(t testing.TB, r *Repo, refspecs ...string) {
	t.Helper()
	if err := r.Fetch(t.Context(), refspecs...); err != nil {
		t.Fatalf("Fetch: %v", err)
	}
}

func diffTrees(t testing.TB, r *Repo, base, head string) *DiffStat {
	t.Helper()
	st, err := r.DiffTrees(t.Context(), base, head)
	if err != nil {
		t.Fatalf("DiffTrees(%s, %s): %v", base, head, err)
	}
	return st
}

// wantDiff asserts totals and the exact set of file entries.
func wantDiff(t testing.TB, st *DiffStat, added, removed int64, files ...FileStat) {
	t.Helper()
	if st.Added != added || st.Removed != removed {
		t.Errorf("totals: got +%d/-%d, want +%d/-%d", st.Added, st.Removed, added, removed)
	}
	byPath := func(a, b FileStat) int { return cmp.Compare(a.Path, b.Path) }
	got := slices.SortedFunc(slices.Values(st.Files), byPath)
	want := slices.SortedFunc(slices.Values(files), byPath)
	if !slices.Equal(got, want) {
		t.Errorf("files:\n got  %+v\n want %+v", got, want)
	}
}

func logAll(t testing.TB, r *Repo, tip string, exclude ...string) []Commit {
	t.Helper()
	var all []Commit
	err := r.Log(t.Context(), tip, exclude, func(batch []Commit) error {
		all = append(all, batch...)
		return nil
	})
	if err != nil {
		t.Fatalf("Log(%s, %v): %v", tip, exclude, err)
	}
	return all
}

func shas(commits []Commit) []string {
	out := make([]string, len(commits))
	for i, c := range commits {
		out[i] = c.SHA
	}
	slices.Sort(out)
	return out
}

func sorted(s ...string) []string {
	out := slices.Clone(s)
	slices.Sort(out)
	return out
}

func getCommit(t testing.TB, r *Repo, sha string) *Commit {
	t.Helper()
	c, err := r.GetCommit(t.Context(), sha)
	if err != nil {
		t.Fatalf("GetCommit(%s): %v", sha, err)
	}
	return c
}

func resolve(t testing.TB, r *Repo, ref string) (string, bool) {
	t.Helper()
	sha, ok, err := r.ResolveRef(t.Context(), ref)
	if err != nil {
		t.Fatalf("ResolveRef(%s): %v", ref, err)
	}
	return sha, ok
}

// recorder is a stand-in for the git binary that logs argv and the complete
// environment of every invocation and then becomes the real git. It shows
// what actually crosses the process boundary.
type recorder struct {
	t    testing.TB
	path string // use as Options.GitPath
	log  string
}

// newRecorder creates the stand-in. prelude is shell code that runs after
// logging and before the real git; it can `exit` to fake an outcome. $1 is the
// git subcommand.
func newRecorder(t testing.TB, prelude string) *recorder {
	t.Helper()
	dir := t.TempDir()
	rec := &recorder{t: t, path: filepath.Join(dir, "git"), log: filepath.Join(dir, "calls.log")}
	script := fmt.Sprintf(`#!/bin/sh
{
	echo '=== call'
	for a in "$@"; do printf 'arg %%s\n' "$a"; done
	env | sed 's/^/env /'
} >> '%s'
%s
exec '%s' "$@"
`, rec.log, prelude, realGit(t))
	if err := os.WriteFile(rec.path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return rec
}

type invocation struct {
	args []string
	env  map[string]string
}

// config returns the configuration passed through GIT_CONFIG_KEY_n/VALUE_n.
func (i invocation) config() map[string]string {
	cfg := map[string]string{}
	for k, v := range i.env {
		if n, ok := strings.CutPrefix(k, "GIT_CONFIG_KEY_"); ok {
			cfg[v] = i.env["GIT_CONFIG_VALUE_"+n]
		}
	}
	return cfg
}

func (r *recorder) calls() []invocation {
	r.t.Helper()
	data, err := os.ReadFile(r.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var calls []invocation
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case line == "=== call":
			calls = append(calls, invocation{env: map[string]string{}})
		case strings.HasPrefix(line, "arg "):
			c := &calls[len(calls)-1]
			c.args = append(c.args, strings.TrimPrefix(line, "arg "))
		case strings.HasPrefix(line, "env "):
			k, v, _ := strings.Cut(strings.TrimPrefix(line, "env "), "=")
			calls[len(calls)-1].env[k] = v
		}
	}
	return calls
}

// subcommands lists the git subcommand of every recorded invocation.
func (r *recorder) subcommands() []string {
	var out []string
	for _, c := range r.calls() {
		if len(c.args) > 0 {
			out = append(out, c.args[0])
		}
	}
	return out
}
