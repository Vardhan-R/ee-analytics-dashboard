package gitx

import (
	"errors"
	"strings"
	"testing"
)

func TestUnavailableCommit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")
	f.write("f.txt", "1\n2\n")
	head := f.commit("c2")
	tree := f.rev(head + "^{tree}")
	blob := f.rev(head + ":f.txt")
	r := cloneOf(t, newGit(t, nil), f)

	noCallback := func([]Commit) error {
		t.Error("callback ran although a revision is unavailable")
		return nil
	}
	calls := map[string]func() error{
		"DiffTrees absent base":        func() error { _, err := r.DiffTrees(ctx, absentSHA, head); return err },
		"DiffTrees absent head":        func() error { _, err := r.DiffTrees(ctx, head, absentSHA); return err },
		"DiffTrees absent root":        func() error { _, err := r.DiffTrees(ctx, "", absentSHA); return err },
		"DiffTrees both absent":        func() error { _, err := r.DiffTrees(ctx, absentSHA, absentSHA); return err },
		"GetCommit absent":             func() error { _, err := r.GetCommit(ctx, absentSHA); return err },
		"GetCommit SHA-256 ID":         func() error { _, err := r.GetCommit(ctx, strings.Repeat("ab", 32)); return err },
		"DiffTrees SHA-256 ID":         func() error { _, err := r.DiffTrees(ctx, "", strings.Repeat("ab", 32)); return err },
		"GetCommit of a tree":          func() error { _, err := r.GetCommit(ctx, tree); return err },
		"GetCommit of a blob":          func() error { _, err := r.GetCommit(ctx, blob); return err },
		"Log absent tip":               func() error { return r.Log(ctx, absentSHA, nil, noCallback) },
		"Log absent exclusion":         func() error { return r.Log(ctx, head, []string{absentSHA}, noCallback) },
		"Log from a tree":              func() error { return r.Log(ctx, tree, nil, noCallback) },
		"IsAncestor absent ancestor":   func() error { _, err := r.IsAncestor(ctx, absentSHA, head); return err },
		"IsAncestor absent descendant": func() error { _, err := r.IsAncestor(ctx, head, absentSHA); return err },
		"MergeBase absent":             func() error { _, _, err := r.MergeBase(ctx, head, absentSHA); return err },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			err := call()
			if !errors.Is(err, ErrCommitUnavailable) {
				t.Fatalf("err = %v, want ErrCommitUnavailable", err)
			}
			if errors.Is(err, ErrInvalidArgument) {
				t.Errorf("a well-formed ID was reported as invalid: %v", err)
			}
		})
	}

	for name, sha := range map[string]string{"absent": absentSHA, "tree": tree, "blob": blob, "SHA-256 ID": strings.Repeat("ab", 32)} {
		if has, err := r.HasCommit(ctx, sha); err != nil || has {
			t.Errorf("HasCommit(%s) = %v, %v; want false, nil", name, has, err)
		}
	}
	if has, err := r.HasCommit(ctx, head); err != nil || !has {
		t.Errorf("HasCommit(head) = %v, %v; want true, nil", has, err)
	}
}

// Nothing that fails validation may reach git: the recorder would log the
// process.
func TestInvalidArgumentsNeverReachGit(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	head := f.commit("c1")

	rec := newRecorder(t, "")
	g := newGit(t, func(o *Options) { o.GitPath = rec.path })
	r := cloneOf(t, g, f)
	before := len(rec.calls())
	if before == 0 {
		t.Fatal("recorder saw no git invocation during setup")
	}

	badSHAs := []string{
		"", "HEAD", "main", "refs/heads/main", "--upload-pack=x", "-x", "--all",
		head[:39], head + "0", head[:7], strings.ToUpper(head),
		head + "\n", " " + head, head + " ", "^" + head[1:], head[:39] + "g",
		head + "^{tree}", head[:38] + "..", head + "\x00", "@{-1}",
		strings.Repeat("a", 63), strings.Repeat("a", 65),
	}
	badRefs := []string{
		"", "main", "HEAD", "heads/main", "--upload-pack=x", "-x", "refs", "refs/",
		"refs/heads/../x", "refs/heads/a..b", "refs/heads/a b", "refs/heads/a~1", "refs/heads/a^",
		"refs/heads/a:b", "refs/heads/a?", "refs/heads/*", "refs/heads/a[1]", "refs/heads/a\\b",
		"refs/heads/a.lock", "refs/heads/a.lock/b", "refs/heads/a/", "refs/heads//a", "refs/heads/a.",
		"refs/heads/.a", "refs/heads/a@{1}", "refs/heads/a\x00b", "refs/heads/a\nb", "refs/heads/a\tb",
		"refs/heads/a\x7fb", "refs/heads/main\n", " refs/heads/main", head,
	}
	badRefspecs := []string{
		"", "--upload-pack=x", "-x", "refs/heads/main", "main:main", "+refs/heads/a:b", "a:refs/heads/b",
		":refs/heads/x", "refs/heads/x:", "^refs/heads/x", "++refs/heads/a:refs/x/a",
		"refs/heads/*:refs/remotes/origin/main", "refs/heads/main:refs/remotes/origin/*",
		"+refs/heads/*/*:refs/x/*/*", "refs/heads/a:refs/heads/b:refs/heads/c",
		"+refs/heads/a b:refs/x/y", "+refs/heads/../x:refs/x/y", "+refs/heads/a:refs/x/y.lock",
		"+refs/heads/a:refs/x/y\n", "+HEAD:refs/x/head",
	}
	badKeys := []string{
		"", ".", "..", ".git", ".home", "../x", "a/b", "a\\b", "-x", "_x", "a b", "a\x00", "a\n",
		"ключ", strings.Repeat("k", 129),
	}

	check := func(what, value string, err error) {
		t.Helper()
		if !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%s %q: err = %v, want ErrInvalidArgument", what, value, err)
		}
	}
	never := func([]Commit) error { t.Error("callback ran for invalid input"); return nil }
	for _, s := range badSHAs {
		_, err := r.DiffTrees(ctx, head, s)
		check("DiffTrees head", s, err)
		if s != "" { // "" is the empty tree
			_, err = r.DiffTrees(ctx, s, head)
			check("DiffTrees base", s, err)
		}
		_, err = r.GetCommit(ctx, s)
		check("GetCommit", s, err)
		_, err = r.HasCommit(ctx, s)
		check("HasCommit", s, err)
		_, err = r.IsAncestor(ctx, s, head)
		check("IsAncestor ancestor", s, err)
		_, err = r.IsAncestor(ctx, head, s)
		check("IsAncestor descendant", s, err)
		_, _, err = r.MergeBase(ctx, s, head)
		check("MergeBase a", s, err)
		_, _, err = r.MergeBase(ctx, head, s)
		check("MergeBase b", s, err)
		check("Log tip", s, r.Log(ctx, s, nil, never))
		check("Log exclusion", s, r.Log(ctx, head, []string{head, s}, never))
	}
	for _, s := range badRefs {
		_, _, err := r.ResolveRef(ctx, s)
		check("ResolveRef", s, err)
	}
	for _, s := range badRefspecs {
		check("Fetch refspec", s, r.Fetch(ctx, s))
		check("Fetch second refspec", s, r.Fetch(ctx, "+refs/pull/*/merge:refs/remotes/pull/*/merge", s))
	}
	for _, s := range badKeys {
		_, err := g.Open(s)
		check("Open", s, err)
	}

	if after := rec.calls(); len(after) != before {
		t.Errorf("git ran %d times for invalid input: %v", len(after)-before, rec.subcommands()[before:])
	}
}

func TestValidNamesAreAccepted(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	head := f.commit("c1")
	unicodeBranch := "feature/ünï-文件"
	f.git("branch", unicodeBranch)
	f.git("branch", "release/1.0")
	f.git("tag", "v1")
	f.git("tag", "-a", "-m", "annotated", "v2")
	f.git("update-ref", "refs/pull/7/merge", head)
	f.git("update-ref", "refs/pull/8/head", head)

	g := newGit(t, nil)
	r := cloneOf(t, g, f)

	for _, branch := range []string{"main", unicodeBranch, "release/1.0"} {
		if sha, ok := resolve(t, r, "refs/heads/"+branch); !ok || sha != head {
			t.Errorf("ResolveRef(%s) = %s, %v; want %s", branch, sha, ok, head)
		}
	}
	// Tags are not fetched, and a name is never matched by prefix.
	for _, ref := range []string{"refs/heads/nope", "refs/heads/release", "refs/heads/release/1", "refs/tags/v1", "refs/tags/v2", "refs/pull/7/merge"} {
		if sha, ok := resolve(t, r, ref); ok {
			t.Errorf("ResolveRef(%s) = %s, want not found", ref, sha)
		}
	}

	// An extra refspec is fetched in addition to the branches, which keep
	// following the remote.
	f.write("f.txt", "1\n2\n")
	moved := f.commit("c2")
	fetch(t, r, "+refs/pull/*/merge:refs/remotes/pull/*/merge")
	if sha, ok := resolve(t, r, "refs/remotes/pull/7/merge"); !ok || sha != head {
		t.Errorf("pull request ref = %s, %v; want %s", sha, ok, head)
	}
	if _, ok := resolve(t, r, "refs/remotes/pull/8/head"); ok {
		t.Error("a ref outside the refspec was fetched")
	}
	if sha, ok := resolve(t, r, "refs/heads/main"); !ok || sha != moved {
		t.Errorf("main = %s, %v after a fetch with an extra refspec; want %s", sha, ok, moved)
	}
	branches, err := r.RemoteBranches(ctx)
	if err != nil || len(branches) != 3 {
		t.Errorf("RemoteBranches = %v, %v; want the 3 branches only", branches, err)
	}

	// The remote rewrites the pull request ref to unrelated history. The
	// local ref follows even though this refspec has no leading '+'.
	rewritten := f.git("commit-tree", "-m", "unrelated", f.rev(head+"^{tree}"))
	f.git("update-ref", "refs/pull/7/merge", rewritten)
	fetch(t, r, "refs/pull/*/merge:refs/remotes/pull/*/merge")
	if sha, ok := resolve(t, r, "refs/remotes/pull/7/merge"); !ok || sha != rewritten {
		t.Errorf("rewritten pull request ref = %s, %v; want %s", sha, ok, rewritten)
	}

	for _, key := range []string{testKey, "a", "Repo_1.v2-x", strings.Repeat("k", 128)} {
		if _, err := g.Open(key); err != nil {
			t.Errorf("Open(%q): %v", key, err)
		}
	}
}
