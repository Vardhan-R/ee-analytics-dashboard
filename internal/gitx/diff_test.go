package gitx

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Every commit of this fixture changes a known number of lines; the
// assertions are those numbers, not whatever git happens to print.
func TestDiffTreesExactCounts(t *testing.T) {
	t.Parallel()
	f := newFixture(t)

	a := lines("a", 1, 20)
	f.write("a.txt", text(a))
	f.write("dir/b.txt", text(lines("b", 1, 3)))
	root := f.commit("root")

	a[1], a[4] = "a 2 edited", "a 5 edited"
	a = append(a, "a 21", "a 22", "a 23")
	f.write("a.txt", text(a))
	edit := f.commit("edit two lines, append three")

	f.remove("dir/b.txt")
	deletion := f.commit("delete b")

	f.git("mv", "a.txt", "renamed.txt")
	rename := f.commit("pure rename")

	if err := os.MkdirAll(filepath.Join(f.dir, "moved"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.git("mv", "renamed.txt", "moved/final.txt")
	a[9] = "a 10 edited"
	a = append(a, "a 24")
	f.write("moved/final.txt", text(a))
	renameEdit := f.commit("rename, edit one line, append one")

	f.writeBytes("blob.bin", []byte{0, 1, 2, 3, 0xff, 0, 'b', 'i', 'n', '\n'})
	f.write("note.txt", "one\ntwo\n")
	binaryAdd := f.commit("add binary and text")

	f.writeBytes("blob.bin", []byte{0, 9, 9, 9, 0xfe, 0, 'B', 'I', 'N', '\n', 0, '\n'})
	binaryEdit := f.commit("change binary")

	empty := f.commit("empty commit")

	const (
		spaces  = "my file.txt"
		unicode = "ünï cödé 文件.txt" // precomposed (NFC) characters
		quoted  = `it's "quoted".txt`
		tab     = "tab\there.txt"
		newline = "new\nline.txt"
		colon   = ":colon.txt"
	)
	f.write(spaces, "1\n")
	f.write(unicode, "1\n2\n")
	f.write(quoted, "1\n2\n3\n")
	f.write(tab, "1\n")
	f.write(newline, "1\n")
	f.write(colon, "1\n")
	odd := f.commit("unusual file names")

	a = slices.Delete(a, 10, 17) // lines 11..17
	a = append(a, "tail 1", "tail 2")
	f.write("moved/final.txt", text(a))
	shrink := f.commit("remove seven lines, add two")

	if err := os.Chmod(filepath.Join(f.dir, "note.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	chmod := f.commit("mode change only")

	f.git("update-index", "--add", "--cacheinfo", "160000,"+root+",vendor/lib")
	subAdd := f.commitIndex("add submodule pointer")
	f.git("update-index", "--add", "--cacheinfo", "160000,"+edit+",vendor/lib")
	subBump := f.commitIndex("move submodule pointer")
	f.git("update-index", "--force-remove", "vendor/lib")
	subDrop := f.commitIndex("remove submodule pointer")

	r := cloneOf(t, newGit(t, nil), f)

	t.Run("root commit against the empty tree", func(t *testing.T) {
		for _, base := range []string{"", EmptyTreeSHA} {
			st := diffTrees(t, r, base, root)
			if st.Base != EmptyTreeSHA || st.Head != root {
				t.Errorf("Base/Head = %s/%s, want %s/%s", st.Base, st.Head, EmptyTreeSHA, root)
			}
			wantDiff(t, st, 23, 0,
				FileStat{Path: "a.txt", ChangeType: "A", Added: 20},
				FileStat{Path: "dir/b.txt", ChangeType: "A", Added: 3},
			)
		}
	})

	t.Run("trees instead of commits", func(t *testing.T) {
		st := diffTrees(t, r, f.rev(root+"^{tree}"), f.rev(edit+"^{tree}"))
		wantDiff(t, st, 5, 2, FileStat{Path: "a.txt", ChangeType: "M", Added: 5, Removed: 2})
	})

	cases := []struct {
		name           string
		base, head     string
		added, removed int64
		files          []FileStat
	}{
		{"edit", root, edit, 5, 2, []FileStat{
			{Path: "a.txt", ChangeType: "M", Added: 5, Removed: 2},
		}},
		{"edit reversed", edit, root, 2, 5, []FileStat{
			{Path: "a.txt", ChangeType: "M", Added: 2, Removed: 5},
		}},
		{"deletion", edit, deletion, 0, 3, []FileStat{
			{Path: "dir/b.txt", ChangeType: "D", Removed: 3},
		}},
		{"pure rename", deletion, rename, 0, 0, []FileStat{
			{Path: "renamed.txt", OldPath: "a.txt", ChangeType: "R"},
		}},
		{"rename with edit", rename, renameEdit, 2, 1, []FileStat{
			{Path: "moved/final.txt", OldPath: "renamed.txt", ChangeType: "R", Added: 2, Removed: 1},
		}},
		{"binary added next to text", renameEdit, binaryAdd, 2, 0, []FileStat{
			{Path: "blob.bin", ChangeType: "A", Binary: true},
			{Path: "note.txt", ChangeType: "A", Added: 2},
		}},
		{"binary changed", binaryAdd, binaryEdit, 0, 0, []FileStat{
			{Path: "blob.bin", ChangeType: "M", Binary: true},
		}},
		{"empty commit", binaryEdit, empty, 0, 0, nil},
		{"unusual file names", empty, odd, 9, 0, []FileStat{
			{Path: spaces, ChangeType: "A", Added: 1},
			{Path: unicode, ChangeType: "A", Added: 2},
			{Path: quoted, ChangeType: "A", Added: 3},
			{Path: tab, ChangeType: "A", Added: 1},
			{Path: newline, ChangeType: "A", Added: 1},
			{Path: colon, ChangeType: "A", Added: 1},
		}},
		{"negative net", odd, shrink, 2, 7, []FileStat{
			{Path: "moved/final.txt", ChangeType: "M", Added: 2, Removed: 7},
		}},
		{"mode change only", shrink, chmod, 0, 0, []FileStat{
			{Path: "note.txt", ChangeType: "M"},
		}},
		{"submodule added", chmod, subAdd, 0, 0, []FileStat{
			{Path: "vendor/lib", ChangeType: "A"},
		}},
		{"submodule moved", subAdd, subBump, 0, 0, []FileStat{
			{Path: "vendor/lib", ChangeType: "M"},
		}},
		{"submodule removed", subBump, subDrop, 0, 0, []FileStat{
			{Path: "vendor/lib", ChangeType: "D"},
		}},
		// Across several commits: the file is followed through both renames
		// (3 lines edited, 4 appended) and b.txt is gone.
		{"range over renames", root, renameEdit, 7, 6, []FileStat{
			{Path: "moved/final.txt", OldPath: "a.txt", ChangeType: "R", Added: 7, Removed: 3},
			{Path: "dir/b.txt", ChangeType: "D", Removed: 3},
		}},
		{"identical sides", shrink, shrink, 0, 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := diffTrees(t, r, tc.base, tc.head)
			if st.Base != tc.base || st.Head != tc.head {
				t.Errorf("Base/Head = %s/%s, want %s/%s", st.Base, st.Head, tc.base, tc.head)
			}
			wantDiff(t, st, tc.added, tc.removed, tc.files...)
			if net := st.Added - st.Removed; net != tc.added-tc.removed {
				t.Errorf("net = %d, want %d", net, tc.added-tc.removed)
			}
		})
	}
}

// A type change between a file and a submodule keeps the file's own lines and
// drops only git's one-line stand-in for the submodule.
func TestDiffTreesFileBecomesSubmodule(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.write("thing", "1\n2\n3\n")
	file := f.commit("thing is a file")
	f.git("rm", "--quiet", "--cached", "thing")
	f.remove("thing")
	f.git("update-index", "--add", "--cacheinfo", "160000,"+file+",thing")
	link := f.commitIndex("thing is a submodule")

	r := cloneOf(t, newGit(t, nil), f)
	wantDiff(t, diffTrees(t, r, file, link), 0, 3, FileStat{Path: "thing", ChangeType: "T", Removed: 3})
	wantDiff(t, diffTrees(t, r, link, file), 3, 0, FileStat{Path: "thing", ChangeType: "T", Added: 3})
}

func TestParseDiffTree(t *testing.T) {
	t.Parallel()
	oid := strings.Repeat("a", 40)
	raw := func(oldMode, newMode, status string, paths ...string) string {
		return ":" + oldMode + " " + newMode + " " + oid + " " + oid + " " + status + "\x00" + strings.Join(paths, "\x00") + "\x00"
	}

	t.Run("paths are taken by position", func(t *testing.T) {
		// Paths that look like records, counts or separators.
		weird := []string{":100644 100644 x y M", "3\t4\tfake", "a\tb\nc", "-\t-\t"}
		in := raw("100644", "100644", "M", weird[0]) +
			raw("100644", "100644", "R087", weird[1], weird[2]) +
			raw("000000", "100644", "A", weird[3]) +
			"1\t2\t" + weird[0] + "\x00" +
			"5\t6\t\x00" + weird[1] + "\x00" + weird[2] + "\x00" +
			"-\t-\t" + weird[3] + "\x00"
		got, err := parseDiffTree(strings.NewReader(in))
		if err != nil {
			t.Fatal(err)
		}
		want := []FileStat{
			{Path: weird[0], ChangeType: "M", Added: 1, Removed: 2},
			{Path: weird[2], OldPath: weird[1], ChangeType: "R", Added: 5, Removed: 6},
			{Path: weird[3], ChangeType: "A", Binary: true},
		}
		if !slices.Equal(got, want) {
			t.Errorf("got  %+v\nwant %+v", got, want)
		}
	})

	t.Run("empty output", func(t *testing.T) {
		got, err := parseDiffTree(strings.NewReader(""))
		if err != nil || len(got) != 0 {
			t.Errorf("got %v, %v", got, err)
		}
	})

	malformed := map[string]string{
		"raw record cut short":         ":100644 100644 " + oid,
		"raw record without path":      ":100644 100644 " + oid + " " + oid + " M\x00",
		"raw record with three fields": ":100644 100644 M\x00p\x00" + "1\t1\tp\x00",
		"rename without second path":   raw("100644", "100644", "R100", "old"),
		"numstat without tabs":         raw("100644", "100644", "M", "p") + "garbage\x00",
		"numstat with words":           raw("100644", "100644", "M", "p") + "one\ttwo\tp\x00",
		"numstat with negative count":  raw("100644", "100644", "M", "p") + "-1\t2\tp\x00",
		"numstat half binary":          raw("100644", "100644", "M", "p") + "-\t2\tp\x00",
		"numstat rename cut short":     raw("100644", "100644", "R100", "old", "new") + "0\t0\t\x00old\x00",
		"missing numstat section":      raw("100644", "100644", "M", "p"),
		"missing raw section":          "1\t1\tp\x00",
		"sections disagree on path":    raw("100644", "100644", "M", "p") + "1\t1\tq\x00",
		"sections disagree on rename":  raw("100644", "100644", "M", "p") + "1\t1\t\x00o\x00p\x00",
		"raw record after numstat":     raw("100644", "100644", "M", "p") + "1\t1\tp\x00" + raw("100644", "100644", "M", "q"),
		"unterminated final record":    raw("100644", "100644", "M", "p") + "1\t1\tp",
	}
	for name, in := range malformed {
		t.Run(name, func(t *testing.T) {
			if got, err := parseDiffTree(strings.NewReader(in)); err == nil {
				t.Errorf("no error, got %+v", got)
			}
		})
	}
}

// One commit that touches about a thousand files in every way at once. The
// expected entry of each file follows from how the fixture changed it, so a
// parser that loses its place in the output cannot go unnoticed.
func TestDiffTreesManyFiles(t *testing.T) {
	t.Parallel()
	const n = 1500
	f := newFixture(t)
	name := func(i int) string { return fmt.Sprintf("src/pkg%02d/file%04d.txt", i%37, i) }
	// Twelve lines that occur in no other file, so renames pair up one way only.
	content := func(i int) []string { return lines(fmt.Sprintf("file %d line", i), 1, 12) }
	for i := 0; i < n; i++ {
		f.write(name(i), text(content(i)))
	}
	base := f.commit("many files")

	var want []FileStat
	var added, removed int64
	expect := func(fs FileStat) {
		want = append(want, fs)
		added += fs.Added
		removed += fs.Removed
	}
	for i := 0; i < n; i++ {
		switch i % 10 {
		case 0: // deleted
			f.remove(name(i))
			expect(FileStat{Path: name(i), ChangeType: "D", Removed: 12})
		case 1: // renamed
			to := fmt.Sprintf("moved/pure%04d.txt", i)
			f.remove(name(i))
			f.write(to, text(content(i)))
			expect(FileStat{Path: to, OldPath: name(i), ChangeType: "R"})
		case 2: // renamed, last line rewritten
			to := fmt.Sprintf("moved/edit%04d.txt", i)
			c := content(i)
			c[11] = fmt.Sprintf("file %d rewritten", i)
			f.remove(name(i))
			f.write(to, text(c))
			expect(FileStat{Path: to, OldPath: name(i), ChangeType: "R", Added: 1, Removed: 1})
		case 3, 4, 5: // first k lines dropped, a lines appended
			k, a := i%3, i%7+1
			c := append(content(i)[k:], lines(fmt.Sprintf("file %d appended", i), 1, a)...)
			f.write(name(i), text(c))
			expect(FileStat{Path: name(i), ChangeType: "M", Added: int64(a), Removed: int64(k)})
		}
	}
	for i := 0; i < 40; i++ {
		p := fmt.Sprintf("added/new%02d.txt", i)
		f.write(p, text(lines(fmt.Sprintf("new %d line", i), 1, i%5+1)))
		expect(FileStat{Path: p, ChangeType: "A", Added: int64(i%5 + 1)})
	}
	for i := 0; i < 10; i++ {
		p := fmt.Sprintf("added/blob%02d.bin", i)
		f.writeBytes(p, []byte{0, byte(i), 0xff, '\n', byte(i), 0})
		expect(FileStat{Path: p, ChangeType: "A", Binary: true})
	}
	head := f.commit("touch everything")

	r := cloneOf(t, newGit(t, nil), f)
	st := diffTrees(t, r, base, head)
	if len(st.Files) != len(want) || len(want) != 950 {
		t.Fatalf("%d files, want %d (fixture: 950)", len(st.Files), len(want))
	}
	wantDiff(t, st, added, removed, want...)
}
