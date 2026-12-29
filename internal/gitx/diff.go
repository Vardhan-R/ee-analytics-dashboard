package gitx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// FileStat is the change of one path between two trees.
type FileStat struct {
	Path, OldPath  string // OldPath set for renames/copies
	ChangeType     string // "A","M","D","R","C","T"
	Added, Removed int64  // 0 for binary files
	Binary         bool
}

// DiffStat is the result of DiffTrees.
type DiffStat struct {
	Base, Head string // Base is EmptyTreeSHA for root diffs
	Files      []FileStat
	Added      int64 // sum over text files
	Removed    int64
}

// diffTreeArgs is the diff policy identified by DiffConfigVersion. Every knob
// that influences the numbers is spelled out instead of left to a default
// that differs between git versions:
//
//	-r                       descend into trees, one entry per file
//	-M50% -l1000             renames at 50% similarity, inexact search skipped above 1000 candidates; no copies
//	--diff-algorithm=myers   also disables per-attribute algorithms
//	--no-ext-diff            never run an external diff driver
//	--no-textconv            never run a textconv filter
//	--no-abbrev -z           full object IDs, NUL-delimited, unquoted paths
//	--raw --numstat          change type and modes, then line counts
func diffTreeArgs(base, head string) []string {
	return []string{
		"diff-tree", "-r", "-M50%", "-l1000", "--diff-algorithm=myers",
		"--no-ext-diff", "--no-textconv", "--no-abbrev", "-z", "--raw", "--numstat",
		"--end-of-options", base, head,
	}
}

// DiffTrees returns per-file line statistics between two commits (or trees). base "" means the empty tree.
// Policy (DiffConfigVersion): rename detection on at git's default 50% similarity (-M), no copy detection,
// binary files reported with Binary=true and zero lines, submodule changes reported as type per git with zero
// lines, no textconv, no external diff, attributes from the repository ignored as far as git allows for a bare
// repo, quotepath off, NUL-delimited parsing. Returns ErrCommitUnavailable (wrapped) when either side is missing.
//
// Paths are the raw bytes stored in the tree. For a type change between a
// file and a submodule the file's own lines are still counted. The exact
// command line is in diffTreeArgs.
//
// In a clone made with PartialCloneFilter, blobs this diff needs and the clone
// lacks are fetched from origin on demand, using AuthHeader.
func (r *Repo) DiffTrees(ctx context.Context, base, head string) (*DiffStat, error) {
	if err := checkSHA("head", head); err != nil {
		return nil, err
	}
	if base == "" {
		base = EmptyTreeSHA
	} else if err := checkSHA("base", base); err != nil {
		return nil, err
	}

	files, err := r.diffTree(ctx, base, head, nil, false)
	if err != nil && exitStatus(err) > 0 {
		if uerr := r.unavailable(ctx, false, base, head); errors.Is(uerr, ErrCommitUnavailable) {
			return nil, uerr
		}
		// Both sides are present. In a partial clone the failure can be a
		// blob that was filtered out; let git fetch what this diff needs.
		if r.isPartialClone(ctx) {
			cfg, cerr := r.remoteConfig(ctx)
			if cerr != nil {
				return nil, cerr
			}
			files, err = r.diffTree(ctx, base, head, cfg, true)
		}
	}
	if err != nil {
		return nil, err
	}

	st := &DiffStat{Base: base, Head: head, Files: files}
	for _, f := range files {
		st.Added += f.Added
		st.Removed += f.Removed
	}
	return st, nil
}

func (r *Repo) diffTree(ctx context.Context, base, head string, cfg []kv, lazy bool) ([]FileStat, error) {
	var files []FileStat
	err := r.stream(ctx, call{op: "diff-tree", args: diffTreeArgs(base, head), cfg: cfg, lazy: lazy}, func(out io.Reader) error {
		var perr error
		files, perr = parseDiffTree(out)
		return perr
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// isPartialClone reports whether origin was ever fetched with an object filter.
func (r *Repo) isPartialClone(ctx context.Context) bool {
	out, err := r.output(ctx, call{op: "config", args: []string{
		"config", "--local", "--type=bool", "--get", "remote.origin.promisor",
	}})
	return err == nil && strings.TrimSpace(string(out)) == "true"
}

const gitlinkMode = "160000"

// rawEntry is one record of `diff-tree --raw -z`.
type rawEntry struct {
	oldMode, newMode string
	status           byte
	path, oldPath    string
}

// parseDiffTree reads the output of `diff-tree -z --raw --numstat`: first one
// raw record per changed path,
//
//	:<mode> <mode> <oid> <oid> <status>[score] NUL <path> NUL [<new path> NUL]
//
// then one numstat record per changed path in the same order,
//
//	<added> TAB <removed> TAB <path> NUL
//	<added> TAB <removed> TAB NUL <old path> NUL <new path> NUL   (rename)
//
// with "-" for both counts of a binary file. Paths are consumed by position,
// so their content (tabs, newlines, a leading ':') cannot confuse the parser.
func parseDiffTree(out io.Reader) ([]FileStat, error) {
	br := bufio.NewReaderSize(out, 64<<10)
	var raws []rawEntry
	var files []FileStat
	for {
		tok, err := readChunk(br)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}

		if strings.HasPrefix(tok, ":") {
			if len(files) > 0 {
				return nil, fmt.Errorf("raw record %s after numstat records", quoteArg(tok))
			}
			e, err := parseRawHeader(tok)
			if err != nil {
				return nil, err
			}
			if e.path, err = mustChunk(br); err != nil {
				return nil, err
			}
			if e.status == 'R' || e.status == 'C' {
				e.oldPath = e.path
				if e.path, err = mustChunk(br); err != nil {
					return nil, err
				}
			}
			raws = append(raws, e)
			continue
		}

		counts := strings.SplitN(tok, "\t", 3)
		if len(counts) != 3 {
			return nil, fmt.Errorf("unexpected numstat record %s", quoteArg(tok))
		}
		var f FileStat
		if counts[0] == "-" && counts[1] == "-" {
			f.Binary = true
		} else {
			var aerr, rerr error
			f.Added, aerr = strconv.ParseInt(counts[0], 10, 64)
			f.Removed, rerr = strconv.ParseInt(counts[1], 10, 64)
			if aerr != nil || rerr != nil || f.Added < 0 || f.Removed < 0 {
				return nil, fmt.Errorf("unexpected numstat record %s", quoteArg(tok))
			}
		}
		if f.Path = counts[2]; f.Path == "" {
			if f.OldPath, err = mustChunk(br); err != nil {
				return nil, err
			}
			if f.Path, err = mustChunk(br); err != nil {
				return nil, err
			}
		}
		files = append(files, f)
	}

	if len(raws) != len(files) {
		return nil, fmt.Errorf("%d raw records but %d numstat records", len(raws), len(files))
	}
	for i := range files {
		f, e := &files[i], raws[i]
		if f.Path != e.path || f.OldPath != e.oldPath {
			return nil, fmt.Errorf("raw record %d (%s) and numstat record (%s) disagree", i, quoteArg(e.path), quoteArg(f.Path))
		}
		f.ChangeType = string(e.status)
		// git diffs a submodule pointer as a one-line pseudo file
		// ("Subproject commit <oid>"); that line is not source text.
		if e.newMode == gitlinkMode && f.Added > 0 {
			f.Added--
		}
		if e.oldMode == gitlinkMode && f.Removed > 0 {
			f.Removed--
		}
	}
	return files, nil
}

func parseRawHeader(tok string) (rawEntry, error) {
	f := strings.Split(tok[1:], " ")
	if len(f) != 5 || len(f[4]) == 0 || f[4][0] < 'A' || f[4][0] > 'Z' {
		return rawEntry{}, fmt.Errorf("unexpected raw record %s", quoteArg(tok))
	}
	return rawEntry{oldMode: f[0], newMode: f[1], status: f[4][0]}, nil
}
