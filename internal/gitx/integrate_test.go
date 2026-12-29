package gitx

import (
	"slices"
	"testing"
)

// A feature branch with two commits changes app.txt by +10/-3. However it is
// integrated, the diff from the target's previous tip to its new tip must
// report exactly that change.
func TestIntegrationStrategies(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	app := lines("app", 1, 30)
	f.write("app.txt", text(app))
	f.write("other.txt", text(lines("other", 1, 5)))
	base := f.commit("base")

	f.checkout("-b", "feature")
	feature := slices.Clone(app)
	feature[2], feature[3], feature[4] = "app 3 feature", "app 4 feature", "app 5 feature"
	f.write("app.txt", text(feature))
	feature1 := f.commit("feature: rewrite three lines") // +3/-3
	feature = append(feature, lines("feature extra", 1, 7)...)
	f.write("app.txt", text(feature))
	feature2 := f.commit("feature: append seven lines") // +7/-0

	// Meanwhile the target moves on in another file.
	f.checkout("main")
	f.write("other.txt", text(lines("other", 1, 7)))
	target := f.commit("target: unrelated change")

	pr := FileStat{Path: "app.txt", ChangeType: "M", Added: 10, Removed: 3}

	// (a) merge commit
	f.checkout("-b", "int-merge", target)
	f.git("merge", "--quiet", "--no-ff", "-m", "merge feature", "feature")
	merge := f.rev("HEAD")

	// (b) squash
	f.checkout("-b", "int-squash", target)
	f.git("merge", "--quiet", "--squash", "feature")
	squash := f.commitIndex("squash feature")

	// (c) rebase onto the target, then fast-forward the target
	f.checkout("-b", "feature-rebased", "feature")
	f.git("rebase", "--quiet", target)
	rebased := f.rev("HEAD")
	f.checkout("-b", "int-rebase", target)
	f.git("merge", "--quiet", "--ff-only", "feature-rebased")

	// (c') plain fast-forward of a target that had not moved
	f.checkout("-b", "int-ff", base)
	f.git("merge", "--quiet", "--ff-only", "feature")

	// (d) the target edited a line the feature rewrote; the conflict is
	// resolved with text that is on neither side, plus one extra line.
	f.checkout("-b", "int-conflict", base)
	conflicting := slices.Clone(app)
	conflicting[3] = "app 4 target"
	f.write("app.txt", text(conflicting))
	conflictTarget := f.commit("target: edit line 4")
	if _, err := f.run(nil, "", "merge", "--no-ff", "-m", "merge feature", "feature"); err == nil {
		t.Fatal("fixture: expected a merge conflict")
	}
	resolved := slices.Clone(feature)
	resolved[3] = "app 4 resolved"
	resolved = slices.Insert(resolved, 5, "resolution extra")
	f.write("app.txt", text(resolved))
	conflictMerge := f.commit("merge feature, resolving the conflict")

	r := cloneOf(t, newGit(t, nil), f)

	tip := func(branch string) string {
		t.Helper()
		sha, ok := resolve(t, r, "refs/heads/"+branch)
		if !ok {
			t.Fatalf("branch %s was not fetched", branch)
		}
		return sha
	}

	t.Run("merge commit", func(t *testing.T) {
		if got := tip("int-merge"); got != merge {
			t.Fatalf("tip = %s, want %s", got, merge)
		}
		c := getCommit(t, r, merge)
		if !slices.Equal(c.Parents, []string{target, feature2}) {
			t.Fatalf("parents = %v, want [target %s, feature %s]", c.Parents, target, feature2)
		}
		wantDiff(t, diffTrees(t, r, c.Parents[0], merge), 10, 3, pr)
		// Against the second parent the diff is what the target brought in,
		// which is why the first parent is the one to use.
		wantDiff(t, diffTrees(t, r, c.Parents[1], merge), 2, 0,
			FileStat{Path: "other.txt", ChangeType: "M", Added: 2})

		// Log reports the same parents, in the same order.
		commits := logAll(t, r, merge, target)
		if got, want := shas(commits), sorted(merge, feature1, feature2); !slices.Equal(got, want) {
			t.Fatalf("commits new on the target = %v, want %v", got, want)
		}
		for _, lc := range commits {
			if lc.SHA == merge && !slices.Equal(lc.Parents, []string{target, feature2}) {
				t.Errorf("Log parents of the merge = %v", lc.Parents)
			}
		}
	})

	t.Run("squash", func(t *testing.T) {
		if got := tip("int-squash"); got != squash {
			t.Fatalf("tip = %s, want %s", got, squash)
		}
		c := getCommit(t, r, squash)
		if !slices.Equal(c.Parents, []string{target}) {
			t.Fatalf("parents = %v, want [%s]", c.Parents, target)
		}
		wantDiff(t, diffTrees(t, r, c.Parents[0], squash), 10, 3, pr)
	})

	t.Run("rebase and fast-forward", func(t *testing.T) {
		if got := tip("int-rebase"); got != rebased {
			t.Fatalf("tip = %s, want %s", got, rebased)
		}
		if rebased == feature2 {
			t.Fatal("fixture: rebase did not rewrite the commits")
		}
		wantDiff(t, diffTrees(t, r, target, rebased), 10, 3, pr)

		commits := logAll(t, r, rebased, target)
		if len(commits) != 2 {
			t.Fatalf("%d commits between old and new tip, want 2", len(commits))
		}
		first := getCommit(t, r, getCommit(t, r, rebased).Parents[0])
		if !slices.Equal(first.Parents, []string{target}) {
			t.Errorf("rebased history does not sit on the target: %v", first.Parents)
		}
		// The per-commit diffs add up to the whole change.
		wantDiff(t, diffTrees(t, r, target, first.SHA), 3, 3,
			FileStat{Path: "app.txt", ChangeType: "M", Added: 3, Removed: 3})
		wantDiff(t, diffTrees(t, r, first.SHA, rebased), 7, 0,
			FileStat{Path: "app.txt", ChangeType: "M", Added: 7})
	})

	t.Run("plain fast-forward", func(t *testing.T) {
		if got := tip("int-ff"); got != feature2 {
			t.Fatalf("tip = %s, want %s", got, feature2)
		}
		wantDiff(t, diffTrees(t, r, base, feature2), 10, 3, pr)
	})

	t.Run("merge with conflict resolution", func(t *testing.T) {
		if got := tip("int-conflict"); got != conflictMerge {
			t.Fatalf("tip = %s, want %s", got, conflictMerge)
		}
		c := getCommit(t, r, conflictMerge)
		if !slices.Equal(c.Parents, []string{conflictTarget, feature2}) {
			t.Fatalf("parents = %v, want [target %s, feature %s]", c.Parents, conflictTarget, feature2)
		}
		// Relative to the target: its lines 3-5 are replaced (the middle one
		// by the resolution), one resolution line and the seven feature
		// lines are new.
		wantDiff(t, diffTrees(t, r, c.Parents[0], conflictMerge), 11, 3,
			FileStat{Path: "app.txt", ChangeType: "M", Added: 11, Removed: 3})
	})
}
