package gitx

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Commit is the metadata of one commit; the message is deliberately not read.
//
// Names and e-mail addresses are the bytes git reports (UTF-8 unless the
// commit says otherwise) and are not validated. A timestamp that git cannot
// report as a number, as in a commit with a mangled ident line, is the Unix
// epoch.
type Commit struct {
	SHA, Tree                     string
	Parents                       []string
	AuthorName, AuthorEmail       string
	AuthorTime                    time.Time // UTC
	CommitterName, CommitterEmail string
	CommitterTime                 time.Time // UTC
}

const logBatchSize = 1000

// logFormat yields five NUL-terminated chunks per commit (the last NUL is the
// -z record terminator). The first chunk holds the fields with a fixed
// alphabet, separated by 0x1f. Names and e-mails each get a chunk of their
// own: they can contain any byte but NUL, including 0x1f, so no separator
// inside a chunk would be safe.
const logFormat = "--format=%H%x1f%T%x1f%P%x1f%at%x1f%ct%x00%an%x00%ae%x00%cn%x00%ce"

func logArgs(extra ...string) []string {
	args := []string{"log", "-z", "--no-use-mailmap", logFormat}
	args = append(args, extra...)
	// Revisions are read from stdin: no argv size limit, nothing to inject.
	return append(args, "--stdin")
}

// Log streams every commit reachable from tip and not reachable from any of
// excludeTips, in batches of up to 1000, without commit messages. Commits
// arrive in git's default order (newest first), which is not a parent order.
// Mailmap is disabled: names and e-mails are those recorded in the commit.
//
// tip and excludeTips are commit IDs; ErrCommitUnavailable (wrapped) is
// returned before any batch is delivered when one of them is not a commit in
// the local clone. An error returned by fn stops the walk and is returned
// unchanged. Each batch is a fresh slice that fn may keep. When Log fails
// after some batches were delivered, the walk is incomplete.
func (r *Repo) Log(ctx context.Context, tip string, excludeTips []string, fn func(batch []Commit) error) error {
	if fn == nil {
		return fmt.Errorf("%w: nil callback", ErrInvalidArgument)
	}
	if err := checkSHA("tip", tip); err != nil {
		return err
	}
	revs := make([]string, 0, 1+len(excludeTips))
	revs = append(revs, tip)
	var stdin strings.Builder
	stdin.WriteString(tip + "\n")
	for _, ex := range excludeTips {
		if err := checkSHA("exclude tip", ex); err != nil {
			return err
		}
		revs = append(revs, ex)
		stdin.WriteString("^" + ex + "\n")
	}
	// git silently skips revisions that are not commits, so check first.
	if err := r.unavailable(ctx, true, revs...); err != nil {
		return err
	}
	return r.stream(ctx, call{op: "log", args: logArgs(), stdin: stdin.String()}, func(out io.Reader) error {
		return readCommits(out, logBatchSize, fn)
	})
}

// GetCommit returns the metadata of one commit, or ErrCommitUnavailable
// (wrapped) when sha is not a commit in the local clone.
func (r *Repo) GetCommit(ctx context.Context, sha string) (*Commit, error) {
	if err := checkSHA("commit", sha); err != nil {
		return nil, err
	}
	var found []Commit
	err := r.stream(ctx, call{op: "log", args: logArgs("--no-walk"), stdin: sha + "\n"}, func(out io.Reader) error {
		return readCommits(out, logBatchSize, func(batch []Commit) error {
			found = append(found, batch...)
			return nil
		})
	})
	if err != nil {
		return nil, r.explain(ctx, err, true, sha)
	}
	// A tree or blob produces no output, a tag is peeled to another object.
	if len(found) != 1 || found[0].SHA != sha {
		return nil, fmt.Errorf("%w: %s is not a commit", ErrCommitUnavailable, sha)
	}
	return &found[0], nil
}

var errTruncated = errors.New("truncated output")

// readChunk returns the next NUL-terminated chunk without its terminator.
// io.EOF means a clean end of the stream.
func readChunk(br *bufio.Reader) (string, error) {
	s, err := br.ReadString(0)
	switch {
	case err == nil:
		return s[:len(s)-1], nil
	case err == io.EOF && s == "":
		return "", io.EOF
	case err == io.EOF:
		return "", errTruncated
	default:
		return "", err
	}
}

// mustChunk is readChunk in a position where the stream may not end.
func mustChunk(br *bufio.Reader) (string, error) {
	s, err := readChunk(br)
	if err == io.EOF {
		return "", errTruncated
	}
	return s, err
}

// readCommits parses logFormat output and delivers it in batches.
func readCommits(out io.Reader, batchSize int, fn func([]Commit) error) error {
	br := bufio.NewReaderSize(out, 64<<10)
	var batch []Commit
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		full := batch
		batch = nil
		if err := fn(full); err != nil {
			return &callbackError{err}
		}
		return nil
	}
	for {
		head, err := readChunk(br)
		if err == io.EOF {
			return flush()
		}
		if err != nil {
			return err
		}
		c, err := parseCommitHead(head)
		if err != nil {
			return err
		}
		for _, field := range []*string{&c.AuthorName, &c.AuthorEmail, &c.CommitterName, &c.CommitterEmail} {
			if *field, err = mustChunk(br); err != nil {
				return err
			}
		}
		batch = append(batch, c)
		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				return err
			}
		}
	}
}

func parseCommitHead(head string) (Commit, error) {
	f := strings.Split(head, "\x1f")
	if len(f) != 5 || !isSHA(f[0]) || !isSHA(f[1]) {
		return Commit{}, fmt.Errorf("unexpected commit record %s", quoteArg(head))
	}
	c := Commit{SHA: f[0], Tree: f[1], AuthorTime: epoch(f[3]), CommitterTime: epoch(f[4])}
	if f[2] != "" {
		c.Parents = strings.Split(f[2], " ")
		for _, p := range c.Parents {
			if !isSHA(p) {
				return Commit{}, fmt.Errorf("unexpected commit record %s", quoteArg(head))
			}
		}
	}
	return c, nil
}

// epoch converts git's seconds-since-1970 to UTC.
func epoch(s string) time.Time {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		n = 0
	}
	return time.Unix(n, 0).UTC()
}
