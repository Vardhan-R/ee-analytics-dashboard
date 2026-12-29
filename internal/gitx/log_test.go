package gitx

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// revList asks the fixture's own git for the expected history.
func (f *fixture) revList(args ...string) []string {
	f.t.Helper()
	out := f.git(append([]string{"rev-list"}, args...)...)
	if out == "" {
		return nil
	}
	return sorted(strings.Split(out, "\n")...)
}

func TestLogWalksHistoryOnce(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	f.commit("c1")
	f.write("f.txt", "1\n2\n")
	fork := f.commit("c2")
	f.write("f.txt", "1\n2\n3\n")
	f.commit("c3")

	f.checkout("-b", "side", fork)
	f.write("side.txt", "s\n")
	f.commit("s1")
	f.write("side.txt", "s\ns\n")
	sideTip := f.commit("s2")

	f.checkout("main")
	f.git("merge", "--quiet", "--no-ff", "-m", "merge side", "side")
	f.write("f.txt", "1\n2\n3\n4\n")
	mainTip := f.commit("c4")

	r := cloneOf(t, newGit(t, nil), f)

	t.Run("everything reachable, exactly once", func(t *testing.T) {
		commits := logAll(t, r, mainTip)
		if len(commits) != 7 {
			t.Errorf("%d commits, want 7", len(commits))
		}
		if got, want := shas(commits), f.revList(mainTip); !slices.Equal(got, want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
		for _, c := range commits {
			if want := f.rev(c.SHA + "^{tree}"); c.Tree != want {
				t.Errorf("%s: tree %s, want %s", c.SHA, c.Tree, want)
			}
			// "<sha> <parent>..." in parent order
			want := strings.Fields(f.git("rev-list", "--parents", "-n", "1", c.SHA))[1:]
			if !slices.Equal(c.Parents, want) {
				t.Errorf("%s: parents %v, want %v", c.SHA, c.Parents, want)
			}
			if !reflect.DeepEqual(c, *getCommit(t, r, c.SHA)) {
				t.Errorf("%s: Log and GetCommit disagree", c.SHA)
			}
		}
	})

	t.Run("a side branch only reaches its own history", func(t *testing.T) {
		if got, want := shas(logAll(t, r, sideTip)), f.revList(sideTip); len(got) != 4 || !slices.Equal(got, want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
	})

	t.Run("exclusions", func(t *testing.T) {
		// What main has that side does not: c3, the merge and c4.
		if got, want := shas(logAll(t, r, mainTip, sideTip)), f.revList(mainTip, "^"+sideTip); len(got) != 3 || !slices.Equal(got, want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
		if got, want := shas(logAll(t, r, mainTip, sideTip, fork)), f.revList(mainTip, "^"+sideTip, "^"+fork); !slices.Equal(got, want) {
			t.Errorf("got  %v\nwant %v", got, want)
		}
		if got := logAll(t, r, mainTip, mainTip); len(got) != 0 {
			t.Errorf("a tip excluded by itself yields %d commits", len(got))
		}
		if got := logAll(t, r, fork, mainTip); len(got) != 0 {
			t.Errorf("an ancestor of the excluded tip yields %d commits", len(got))
		}
	})

	t.Run("incremental after new commits", func(t *testing.T) {
		seen := mainTip
		var added []string
		for i := 1; i <= 3; i++ {
			f.write("f.txt", strings.Repeat("x\n", i))
			added = append(added, f.commit(fmt.Sprintf("later %d", i)))
		}
		fetch(t, r)
		newTip, ok := resolve(t, r, "refs/heads/main")
		if !ok || newTip != added[2] {
			t.Fatalf("main = %s, %v; want %s", newTip, ok, added[2])
		}
		if got := shas(logAll(t, r, newTip, seen)); !slices.Equal(got, sorted(added...)) {
			t.Errorf("got  %v\nwant %v", got, sorted(added...))
		}
	})
}

func TestLogCommitMetadata(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	plain := f.commit("plain")

	// Identities and dates in two different, non-UTC zones.
	f.write("f.txt", "1\n2\n")
	unicode := f.commit("unicode identities",
		"GIT_AUTHOR_NAME=Zoë Åström 山田太郎",
		"GIT_AUTHOR_EMAIL=zoë.åström+dev@exämple.org",
		"GIT_AUTHOR_DATE=2024-03-01T12:34:56+05:30",
		"GIT_COMMITTER_NAME=Çağlar Ünlü",
		"GIT_COMMITTER_EMAIL=caglar@example.com",
		"GIT_COMMITTER_DATE=2024-03-02T01:02:03-08:00",
	)

	// Bytes that would break a naive field or line split.
	f.write("f.txt", "1\n2\n3\n")
	hostile := f.commit("hostile identities",
		"GIT_AUTHOR_NAME=Unit\x1fSep\tTab \"quoted\" O'Brien",
		"GIT_AUTHOR_EMAIL=we ird\x1f@example.com",
		"GIT_COMMITTER_NAME=x\x1f\x1f|\x1fy",
		"GIT_COMMITTER_EMAIL=a\x1fb",
	)

	r := cloneOf(t, newGit(t, nil), f)
	byID := map[string]Commit{}
	for _, c := range logAll(t, r, hostile) {
		byID[c.SHA] = c
	}

	want := map[string]Commit{
		plain: {
			SHA: plain, Tree: f.rev(plain + "^{tree}"),
			AuthorName: "Fixture Author", AuthorEmail: "author@example.com",
			AuthorTime:    fixtureEpoch.Add(time.Minute),
			CommitterName: "Fixture Committer", CommitterEmail: "committer@example.com",
			CommitterTime: fixtureEpoch.Add(time.Minute),
		},
		unicode: {
			SHA: unicode, Tree: f.rev(unicode + "^{tree}"), Parents: []string{plain},
			AuthorName: "Zoë Åström 山田太郎", AuthorEmail: "zoë.åström+dev@exämple.org",
			AuthorTime:    time.Date(2024, 3, 1, 7, 4, 56, 0, time.UTC),
			CommitterName: "Çağlar Ünlü", CommitterEmail: "caglar@example.com",
			CommitterTime: time.Date(2024, 3, 2, 9, 2, 3, 0, time.UTC),
		},
		hostile: {
			SHA: hostile, Tree: f.rev(hostile + "^{tree}"), Parents: []string{unicode},
			AuthorName: "Unit\x1fSep\tTab \"quoted\" O'Brien", AuthorEmail: "we ird\x1f@example.com",
			AuthorTime:    fixtureEpoch.Add(3 * time.Minute),
			CommitterName: "x\x1f\x1f|\x1fy", CommitterEmail: "a\x1fb",
			CommitterTime: fixtureEpoch.Add(3 * time.Minute),
		},
	}
	if len(byID) != len(want) {
		t.Fatalf("%d commits, want %d", len(byID), len(want))
	}
	for sha, w := range want {
		for source, got := range map[string]Commit{"Log": byID[sha], "GetCommit": *getCommit(t, r, sha)} {
			if !reflect.DeepEqual(got, w) {
				t.Errorf("%s(%s):\n got  %+v\n want %+v", source, sha, got, w)
			}
			for name, ts := range map[string]time.Time{"author": got.AuthorTime, "committer": got.CommitterTime} {
				if ts.Location() != time.UTC {
					t.Errorf("%s(%s): %s time is in %v, want UTC", source, sha, name, ts.Location())
				}
			}
		}
	}
}

func TestLogBatches(t *testing.T) {
	t.Parallel()
	const total = 2500
	f := newFixture(t)
	var stream strings.Builder
	for i := 1; i <= total; i++ {
		msg := fmt.Sprintf("bulk %d\n", i)
		fmt.Fprintf(&stream, "commit refs/heads/bulk\ncommitter Bulk <bulk@example.com> %d +0000\ndata %d\n%s\n",
			fixtureEpoch.Unix()+int64(i), len(msg), msg)
	}
	f.gitStdin(stream.String(), "fast-import", "--quiet")

	r := cloneOf(t, newGit(t, nil), f)
	tip, ok := resolve(t, r, "refs/heads/bulk")
	if !ok {
		t.Fatal("bulk branch was not fetched")
	}

	t.Run("sizes", func(t *testing.T) {
		var sizes []int
		var batches [][]Commit
		seen := map[string]int{}
		err := r.Log(t.Context(), tip, nil, func(batch []Commit) error {
			sizes = append(sizes, len(batch))
			batches = append(batches, batch)
			for _, c := range batch {
				seen[c.SHA]++
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(sizes, []int{1000, 1000, 500}) {
			t.Errorf("batch sizes = %v, want [1000 1000 500]", sizes)
		}
		if len(seen) != total {
			t.Errorf("%d distinct commits, want %d", len(seen), total)
		}
		for sha, n := range seen {
			if n != 1 {
				t.Errorf("%s delivered %d times", sha, n)
			}
		}
		// A batch the callback kept is not overwritten by later ones.
		if batches[0][0].SHA != tip || batches[0][0].SHA == batches[1][0].SHA {
			t.Errorf("first batch was reused: %s", batches[0][0].SHA)
		}
		if got, want := slices.Sorted(maps.Keys(seen)), f.revList(tip); !slices.Equal(got, want) {
			t.Error("commits differ from git rev-list")
		}
	})

	t.Run("callback error stops the walk", func(t *testing.T) {
		stop := errors.New("stop here")
		calls := 0
		err := r.Log(t.Context(), tip, nil, func([]Commit) error {
			calls++
			if calls == 2 {
				return stop
			}
			return nil
		})
		if err != stop {
			t.Errorf("err = %v, want the callback's error itself", err)
		}
		if calls != 2 {
			t.Errorf("callback ran %d times, want 2", calls)
		}
	})

	t.Run("callback error on the last, partial batch", func(t *testing.T) {
		stop := errors.New("stop at the end")
		calls := 0
		err := r.Log(t.Context(), tip, nil, func([]Commit) error {
			if calls++; calls == 3 {
				return stop
			}
			return nil
		})
		if err != stop || calls != 3 {
			t.Errorf("err = %v after %d calls, want the callback's error after 3", err, calls)
		}
	})

	t.Run("nil callback", func(t *testing.T) {
		if err := r.Log(t.Context(), tip, nil, nil); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("err = %v, want ErrInvalidArgument", err)
		}
	})
}

// A branch is rewritten on the remote. The ref follows, the old tip drops out
// of the branch's history, and the old commit is still there to diff against.
func TestForcePushedBranch(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.write("f.txt", "1\n")
	mainTip := f.commit("main")
	f.checkout("-b", "topic")
	f.write("f.txt", "1\n2\n")
	kept := f.commit("topic 1")
	f.write("f.txt", "1\n2\n3\n4\n")
	oldTip := f.commit("topic 2")

	r := cloneOf(t, newGit(t, nil), f)
	if got, _ := resolve(t, r, "refs/heads/topic"); got != oldTip {
		t.Fatalf("topic = %s, want %s", got, oldTip)
	}

	f.git("reset", "--quiet", "--hard", kept)
	f.write("f.txt", "1\n2\nrewritten\n")
	newTip := f.commit("topic 2, rewritten")
	fetch(t, r)

	branches, err := r.RemoteBranches(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]string{"refs/heads/main": mainTip, "refs/heads/topic": newTip}; !maps.Equal(branches, want) {
		t.Errorf("RemoteBranches = %v, want %v", branches, want)
	}
	if got, ok := resolve(t, r, "refs/heads/topic"); !ok || got != newTip {
		t.Errorf("ResolveRef(topic) = %s, %v; want %s", got, ok, newTip)
	}
	if got, ok := resolve(t, r, "refs/remotes/origin/topic"); !ok || got != newTip {
		t.Errorf("ResolveRef(local name) = %s, %v; want %s", got, ok, newTip)
	}

	// HasCommit is about the object store, not about reachability.
	for name, sha := range map[string]string{"old tip": oldTip, "new tip": newTip, "kept": kept} {
		if has, err := r.HasCommit(ctx, sha); err != nil || !has {
			t.Errorf("HasCommit(%s) = %v, %v; want true", name, has, err)
		}
	}
	if has, err := r.HasCommit(ctx, absentSHA); err != nil || has {
		t.Errorf("HasCommit(absent) = %v, %v; want false", has, err)
	}

	ancestry := []struct {
		name                 string
		ancestor, descendant string
		want                 bool
	}{
		{"old tip is no longer in the branch", oldTip, newTip, false},
		{"nor the other way round", newTip, oldTip, false},
		{"the kept commit still is", kept, newTip, true},
		{"a commit is its own ancestor", newTip, newTip, true},
		{"main is below both", mainTip, oldTip, true},
	}
	for _, tc := range ancestry {
		got, err := r.IsAncestor(ctx, tc.ancestor, tc.descendant)
		if err != nil || got != tc.want {
			t.Errorf("%s: IsAncestor = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if base, ok, err := r.MergeBase(ctx, oldTip, newTip); err != nil || !ok || base != kept {
		t.Errorf("MergeBase(old, new) = %s, %v, %v; want %s", base, ok, err, kept)
	}

	if got, want := shas(logAll(t, r, newTip)), sorted(mainTip, kept, newTip); !slices.Equal(got, want) {
		t.Errorf("history of the rewritten branch = %v, want %v", got, want)
	}
	// Incremental run with the tip processed last time as exclusion.
	if got := shas(logAll(t, r, newTip, oldTip)); !slices.Equal(got, []string{newTip}) {
		t.Errorf("new since the old tip = %v, want only %s", got, newTip)
	}
	// What the rewrite changed: "3","4" replaced by "rewritten".
	wantDiff(t, diffTrees(t, r, oldTip, newTip), 1, 2, FileStat{Path: "f.txt", ChangeType: "M", Added: 1, Removed: 2})

	t.Run("deleted branch is pruned", func(t *testing.T) {
		f.checkout("main")
		f.git("branch", "--quiet", "-D", "topic")
		fetch(t, r)
		branches, err := r.RemoteBranches(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if want := map[string]string{"refs/heads/main": mainTip}; !maps.Equal(branches, want) {
			t.Errorf("RemoteBranches = %v, want %v", branches, want)
		}
		if sha, ok := resolve(t, r, "refs/heads/topic"); ok {
			t.Errorf("ResolveRef(topic) still resolves to %s", sha)
		}
		if has, err := r.HasCommit(ctx, newTip); err != nil || !has {
			t.Errorf("HasCommit(tip of deleted branch) = %v, %v; want true", has, err)
		}
	})

	t.Run("unrelated histories", func(t *testing.T) {
		f.checkout("--orphan", "island")
		f.write("island.txt", "x\n")
		island := f.commit("island")
		fetch(t, r)
		if base, ok, err := r.MergeBase(ctx, island, mainTip); err != nil || ok {
			t.Errorf("MergeBase = %s, %v, %v; want none", base, ok, err)
		}
		if is, err := r.IsAncestor(ctx, island, mainTip); err != nil || is {
			t.Errorf("IsAncestor = %v, %v; want false", is, err)
		}
	})
}
