package ado

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"time"
)

// Repository is a Git repository of the project.
type Repository struct {
	ID, Name, ProjectID, ProjectName, DefaultBranch string // DefaultBranch "" when absent
	Size                                            int64
	IsDisabled, IsInMaintenance                     bool
	WebURL, RemoteURL                               string
}

type wireRepo struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	DefaultBranch   string `json:"defaultBranch"`
	Size            int64  `json:"size"`
	IsDisabled      bool   `json:"isDisabled"`
	IsInMaintenance bool   `json:"isInMaintenance"`
	RemoteURL       string `json:"remoteUrl"`
	WebURL          string `json:"webUrl"`
	Project         struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"project"`
}

func (w wireRepo) export() Repository {
	return Repository{
		ID: w.ID, Name: w.Name, ProjectID: w.Project.ID, ProjectName: w.Project.Name, DefaultBranch: w.DefaultBranch,
		Size: w.Size, IsDisabled: w.IsDisabled, IsInMaintenance: w.IsInMaintenance, WebURL: w.WebURL, RemoteURL: w.RemoteURL,
	}
}

// ListRepositories returns every Git repository of the project. The endpoint
// is not paginated.
func (c *Client) ListRepositories(ctx context.Context) ([]Repository, error) {
	var out listOf[wireRepo]
	if _, err := c.get(ctx, c.projectURL+"/_apis/git/repositories", nil, &out); err != nil {
		return nil, fmt.Errorf("ado: list repositories: %w", err)
	}
	return mapSlice(out.Value, wireRepo.export), nil
}

// repoURL builds a URL below one repository; repoID may be a GUID or a name.
func (c *Client) repoURL(repoID string, segs ...string) (string, error) {
	return endpoint(c.projectURL+"/_apis/git/repositories", append([]string{repoID}, segs...)...)
}

// prURL builds a URL below one pull request.
func (c *Client) prURL(repoID string, prID int64, segs ...string) (string, error) {
	id, err := decimal("pull request id", prID)
	if err != nil {
		return "", err
	}
	return c.repoURL(repoID, append([]string{"pullRequests", id}, segs...)...)
}

// IdentityRef is the short identity reference embedded in Git resources. It is
// decoded directly: encoding/json matches the camelCase keys case-insensitively.
type IdentityRef struct {
	ID, DisplayName, UniqueName, Descriptor string
	IsContainer                             bool
}

// Reviewer is a pull-request reviewer and their current vote
// (10 approved, 5 approved with suggestions, 0 none, -5 waiting, -10 rejected).
type Reviewer struct {
	IdentityRef
	Vote                    int
	IsRequired, HasDeclined bool
}

// PullRequest holds the review metadata of a pull request. Title, description
// and merge commit message are deliberately absent.
type PullRequest struct {
	ID                                                            int64
	RepositoryID, Status                                          string
	IsDraft                                                       bool
	CreatedBy                                                     IdentityRef
	ClosedBy                                                      *IdentityRef // only from GetPullRequest
	CreationDate                                                  time.Time
	ClosedDate                                                    *time.Time
	SourceRefName, TargetRefName, MergeStatus, MergeStrategy      string
	LastMergeSourceCommit, LastMergeTargetCommit, LastMergeCommit string
	Reviewers                                                     []Reviewer
	SupportsIterations                                            bool
}

type commitRef struct {
	CommitID string `json:"commitId"`
}

type wirePR struct {
	ID                    int64        `json:"pullRequestId"`
	Status                string       `json:"status"`
	IsDraft               bool         `json:"isDraft"`
	CreatedBy             IdentityRef  `json:"createdBy"`
	ClosedBy              *IdentityRef `json:"closedBy"`
	CreationDate          timestamp    `json:"creationDate"`
	ClosedDate            timestamp    `json:"closedDate"`
	SourceRefName         string       `json:"sourceRefName"`
	TargetRefName         string       `json:"targetRefName"`
	MergeStatus           string       `json:"mergeStatus"`
	LastMergeSourceCommit commitRef    `json:"lastMergeSourceCommit"`
	LastMergeTargetCommit commitRef    `json:"lastMergeTargetCommit"`
	LastMergeCommit       commitRef    `json:"lastMergeCommit"`
	Reviewers             []Reviewer   `json:"reviewers"`
	SupportsIterations    bool         `json:"supportsIterations"`
	CompletionOptions     struct {
		MergeStrategy string `json:"mergeStrategy"`
	} `json:"completionOptions"`
	Repository struct {
		ID string `json:"id"`
	} `json:"repository"`
}

func (w wirePR) export() PullRequest {
	return PullRequest{
		ID: w.ID, RepositoryID: w.Repository.ID, Status: w.Status, IsDraft: w.IsDraft,
		CreatedBy: w.CreatedBy, ClosedBy: w.ClosedBy,
		CreationDate: w.CreationDate.Time, ClosedDate: w.ClosedDate.ptr(),
		SourceRefName: w.SourceRefName, TargetRefName: w.TargetRefName,
		MergeStatus: w.MergeStatus, MergeStrategy: w.CompletionOptions.MergeStrategy,
		LastMergeSourceCommit: w.LastMergeSourceCommit.CommitID,
		LastMergeTargetCommit: w.LastMergeTargetCommit.CommitID,
		LastMergeCommit:       w.LastMergeCommit.CommitID,
		Reviewers:             w.Reviewers, SupportsIterations: w.SupportsIterations,
	}
}

// PRQuery filters ListPullRequests.
type PRQuery struct {
	Status        string // "all" default
	TimeRangeType string // "created" or "closed"; required when MinTime/MaxTime set
	MinTime       *time.Time
	MaxTime       *time.Time
	TargetRefName string
}

func (q PRQuery) values() (url.Values, error) {
	status := cmp.Or(q.Status, "all")
	if !slices.Contains([]string{"all", "active", "completed", "abandoned"}, status) {
		return nil, fmt.Errorf("ado: unsupported pull request status %q", status)
	}
	v := url.Values{"searchCriteria.status": {status}}
	switch q.TimeRangeType {
	case "created", "closed":
		v.Set("searchCriteria.queryTimeRangeType", q.TimeRangeType)
	case "":
		if q.MinTime != nil || q.MaxTime != nil {
			return nil, errors.New("ado: PRQuery.TimeRangeType is required when MinTime or MaxTime is set")
		}
	default:
		return nil, fmt.Errorf("ado: unsupported pull request time range type %q", q.TimeRangeType)
	}
	if q.MinTime != nil {
		v.Set("searchCriteria.minTime", lowerBound(*q.MinTime))
	}
	if q.MaxTime != nil {
		v.Set("searchCriteria.maxTime", upperBound(*q.MaxTime))
	}
	if q.TargetRefName != "" {
		v.Set("searchCriteria.targetRefName", q.TargetRefName)
	}
	return v, nil
}

// ListPullRequests pages with $top/$skip and calls fn once per non-empty page;
// it stops on the first fn error and returns it unchanged.
//
// MinTime and MaxTime are sent in whole seconds, rounded outwards. Offset
// paging is not a snapshot: pull requests opened or closed during the walk can
// shift later pages, so callers should de-duplicate by ID.
func (c *Client) ListPullRequests(ctx context.Context, repoID string, q PRQuery, fn func(page []PullRequest) error) error {
	u, err := c.repoURL(repoID, "pullrequests")
	if err != nil {
		return err
	}
	v, err := q.values()
	if err != nil {
		return err
	}
	v.Set("$top", strconv.Itoa(c.pageSize))
	for skip, prevFirst := 0, int64(0); ; skip += c.pageSize {
		v.Set("$skip", strconv.Itoa(skip))
		var out listOf[wirePR]
		if _, err := c.get(ctx, u, v, &out); err != nil {
			return fmt.Errorf("ado: list pull requests (skip %d): %w", skip, err)
		}
		if len(out.Value) > 0 {
			if skip > 0 && out.Value[0].ID == prevFirst {
				return fmt.Errorf("ado: list pull requests: page at skip %d repeats the previous page", skip)
			}
			prevFirst = out.Value[0].ID
			if err := fn(mapSlice(out.Value, wirePR.export)); err != nil {
				return err
			}
		}
		if len(out.Value) < c.pageSize {
			return nil
		}
	}
}

// GetPullRequest fetches one pull request; unlike list items it carries ClosedBy.
func (c *Client) GetPullRequest(ctx context.Context, repoID string, prID int64) (*PullRequest, error) {
	id, err := decimal("pull request id", prID)
	if err != nil {
		return nil, err
	}
	u, err := c.repoURL(repoID, "pullrequests", id)
	if err != nil {
		return nil, err
	}
	var out wirePR
	if _, err := c.get(ctx, u, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: get pull request %d: %w", prID, err)
	}
	pr := out.export()
	return &pr, nil
}

// Iteration is one push to (or rebase of) a pull request's source branch.
type Iteration struct {
	ID                                       int
	CreatedDate, UpdatedDate                 time.Time
	Reason                                   string // "create", "push", "forcePush", "rebase", …
	SourceCommit, TargetCommit, CommonCommit string
	Author                                   IdentityRef
	HasMoreCommits                           bool
}

type wireIteration struct {
	ID             int         `json:"id"`
	CreatedDate    timestamp   `json:"createdDate"`
	UpdatedDate    timestamp   `json:"updatedDate"`
	Reason         string      `json:"reason"`
	Source         commitRef   `json:"sourceRefCommit"`
	Target         commitRef   `json:"targetRefCommit"`
	Common         commitRef   `json:"commonRefCommit"`
	Author         IdentityRef `json:"author"`
	HasMoreCommits bool        `json:"hasMoreCommits"`
}

func (w wireIteration) export() Iteration {
	return Iteration{
		ID: w.ID, CreatedDate: w.CreatedDate.Time, UpdatedDate: w.UpdatedDate.Time, Reason: w.Reason,
		SourceCommit: w.Source.CommitID, TargetCommit: w.Target.CommitID, CommonCommit: w.Common.CommitID,
		Author: w.Author, HasMoreCommits: w.HasMoreCommits,
	}
}

// ListIterations returns all iterations of a pull request, oldest first. The
// endpoint is not paginated.
func (c *Client) ListIterations(ctx context.Context, repoID string, prID int64) ([]Iteration, error) {
	u, err := c.prURL(repoID, prID, "iterations")
	if err != nil {
		return nil, err
	}
	var out listOf[wireIteration]
	if _, err := c.get(ctx, u, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: list iterations of pull request %d: %w", prID, err)
	}
	return mapSlice(out.Value, wireIteration.export), nil
}

// IterationChange is one changed file of an iteration. Azure DevOps reports
// which files changed, never how much of them.
type IterationChange struct {
	ChangeTrackingID           int
	ChangeType                 string // "add", "edit", "delete", "rename", "edit, rename", …
	Path, OriginalPath         string
	ObjectID, OriginalObjectID string
}

type wireChange struct {
	ChangeTrackingID int    `json:"changeTrackingId"`
	ChangeType       string `json:"changeType"`
	OriginalPath     string `json:"originalPath"`
	Item             struct {
		ObjectID         string `json:"objectId"`
		OriginalObjectID string `json:"originalObjectId"`
		Path             string `json:"path"`
	} `json:"item"`
}

func (w wireChange) export() IterationChange {
	return IterationChange{
		ChangeTrackingID: w.ChangeTrackingID, ChangeType: w.ChangeType, Path: w.Item.Path, OriginalPath: w.OriginalPath,
		ObjectID: w.Item.ObjectID, OriginalObjectID: w.Item.OriginalObjectID,
	}
}

// ListIterationChanges returns every changed file of an iteration, following
// nextSkip/nextTop until the server reports no more. compareTo 0 = full change
// list of the iteration against its base; otherwise only what changed since
// that earlier iteration.
func (c *Client) ListIterationChanges(ctx context.Context, repoID string, prID int64, iterationID, compareTo int) ([]IterationChange, error) {
	iter, err := decimal("iteration id", int64(iterationID))
	if err != nil {
		return nil, err
	}
	if compareTo < 0 {
		return nil, fmt.Errorf("ado: invalid compareTo iteration %d", compareTo)
	}
	u, err := c.prURL(repoID, prID, "iterations", iter, "changes")
	if err != nil {
		return nil, err
	}
	v := url.Values{}
	if compareTo > 0 {
		v.Set("$compareTo", strconv.Itoa(compareTo))
	}
	all := []IterationChange{}
	for skip, top := 0, c.pageSize; ; {
		v.Set("$top", strconv.Itoa(top))
		v.Set("$skip", strconv.Itoa(skip))
		var out struct {
			Entries  []wireChange `json:"changeEntries"`
			NextSkip int          `json:"nextSkip"`
			NextTop  int          `json:"nextTop"`
		}
		if _, err := c.get(ctx, u, v, &out); err != nil {
			return nil, fmt.Errorf("ado: list changes of pull request %d iteration %d: %w", prID, iterationID, err)
		}
		all = append(all, mapSlice(out.Entries, wireChange.export)...)
		if out.NextSkip <= 0 && out.NextTop <= 0 {
			return all, nil
		}
		if out.NextSkip <= skip {
			return nil, fmt.Errorf("ado: list changes of pull request %d iteration %d: paging did not advance (nextSkip %d after skip %d)",
				prID, iterationID, out.NextSkip, skip)
		}
		skip = out.NextSkip
		if out.NextTop > 0 {
			top = out.NextTop
		}
	}
}

// Comment is one comment of a thread, without its text.
type Comment struct {
	ID, ParentID                                           int
	Author                                                 IdentityRef
	Type                                                   string // "text","system","codeChange","" (unknown)
	PublishedDate, LastUpdatedDate, LastContentUpdatedDate time.Time
	IsDeleted                                              bool
	ContentLength                                          int // bytes of UTF-8; the content itself is never kept
}

type wireComment struct {
	ID                     int         `json:"id"`
	ParentID               int         `json:"parentCommentId"`
	Author                 IdentityRef `json:"author"`
	Type                   string      `json:"commentType"`
	PublishedDate          timestamp   `json:"publishedDate"`
	LastUpdatedDate        timestamp   `json:"lastUpdatedDate"`
	LastContentUpdatedDate timestamp   `json:"lastContentUpdatedDate"`
	IsDeleted              bool        `json:"isDeleted"`
	Content                textLen     `json:"content"`
}

func (w wireComment) export() Comment {
	if w.Type == "unknown" {
		w.Type = ""
	}
	return Comment{
		ID: w.ID, ParentID: w.ParentID, Author: w.Author, Type: w.Type,
		PublishedDate: w.PublishedDate.Time, LastUpdatedDate: w.LastUpdatedDate.Time,
		LastContentUpdatedDate: w.LastContentUpdatedDate.Time,
		IsDeleted:              w.IsDeleted, ContentLength: int(w.Content),
	}
}

// Thread is a pull-request comment thread: either a human discussion
// (ThreadType "") or a system event such as a vote or a push.
type Thread struct {
	ID                             int64
	PublishedDate, LastUpdatedDate time.Time
	IsDeleted                      bool
	Status                         string // "active", "fixed", "closed", … or "" when absent
	Comments                       []Comment
	ThreadType                     string       // CodeReviewThreadType, "" for human discussion threads
	VoteResult                     *int         // set for VoteUpdate threads
	VotedBy                        *IdentityRef // resolved via the thread identities map
	RefNewHeadCommit               string       // set for RefUpdate threads
	RefUpdatedBy                   *IdentityRef
	HasFileContext                 bool
	IterFirst, IterSecond          *int // pullRequestThreadContext.iterationContext (tracked/current context)
	OrigIterFirst, OrigIterSecond  *int // pullRequestThreadContext.trackingCriteria (original context), when present
	ChangeTrackingID               *int
}

type wireIterContext struct {
	First  *int `json:"firstComparingIteration"`
	Second *int `json:"secondComparingIteration"`
}

type wireThread struct {
	ID              int64         `json:"id"`
	PublishedDate   timestamp     `json:"publishedDate"`
	LastUpdatedDate timestamp     `json:"lastUpdatedDate"`
	IsDeleted       bool          `json:"isDeleted"`
	Status          string        `json:"status"`
	Comments        []wireComment `json:"comments"`
	// Only the review-event keys are decoded; every other property is dropped.
	Properties struct {
		ThreadType    scalar `json:"CodeReviewThreadType"`
		VoteResult    scalar `json:"CodeReviewVoteResult"`
		VotedBy       scalar `json:"CodeReviewVotedByIdentity"`
		VoteInitiator scalar `json:"CodeReviewVotedByInitiatorIdentity"`
		RefNewHead    scalar `json:"CodeReviewRefNewHeadCommit"`
		RefUpdatedBy  scalar `json:"CodeReviewRefUpdatedByIdentity"`
	} `json:"properties"`
	Identities    map[string]IdentityRef `json:"identities"`
	ThreadContext *struct {
		FilePath string `json:"filePath"`
	} `json:"threadContext"`
	PRContext *struct {
		IterationContext *wireIterContext `json:"iterationContext"`
		TrackingCriteria *wireIterContext `json:"trackingCriteria"`
		ChangeTrackingID *int             `json:"changeTrackingId"`
	} `json:"pullRequestThreadContext"`
}

// identity resolves the first key that names an entry of the thread's
// identities map; property values such as "1" are keys into that map.
func (w wireThread) identity(keys ...scalar) *IdentityRef {
	for _, k := range keys {
		if ref, ok := w.Identities[string(k)]; ok && k != "" {
			return &ref
		}
	}
	return nil
}

func (w wireThread) export() Thread {
	p := w.Properties
	t := Thread{
		ID: w.ID, PublishedDate: w.PublishedDate.Time, LastUpdatedDate: w.LastUpdatedDate.Time,
		IsDeleted: w.IsDeleted, Status: w.Status, Comments: mapSlice(w.Comments, wireComment.export),
		ThreadType: string(p.ThreadType), RefNewHeadCommit: string(p.RefNewHead),
		// The voter falls back to the initiator when the voter key is missing.
		VotedBy: w.identity(p.VotedBy, p.VoteInitiator), RefUpdatedBy: w.identity(p.RefUpdatedBy),
		HasFileContext: w.ThreadContext != nil && w.ThreadContext.FilePath != "",
	}
	if n, ok := p.VoteResult.int(); ok {
		vote := int(n)
		t.VoteResult = &vote
	}
	if pc := w.PRContext; pc != nil {
		t.ChangeTrackingID = pc.ChangeTrackingID
		if ic := pc.IterationContext; ic != nil {
			t.IterFirst, t.IterSecond = ic.First, ic.Second
		}
		if tc := pc.TrackingCriteria; tc != nil {
			t.OrigIterFirst, t.OrigIterSecond = tc.First, tc.Second
		}
	}
	return t
}

// ListThreads returns every comment thread of a pull request, system threads
// included. The endpoint is not paginated. Comment text is reduced to its
// length while decoding.
func (c *Client) ListThreads(ctx context.Context, repoID string, prID int64) ([]Thread, error) {
	u, err := c.prURL(repoID, prID, "threads")
	if err != nil {
		return nil, err
	}
	var out listOf[wireThread]
	if _, err := c.get(ctx, u, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: list threads of pull request %d: %w", prID, err)
	}
	return mapSlice(out.Value, wireThread.export), nil
}

// Commit is the metadata of one commit, without its message.
type Commit struct {
	ID, TreeID                    string
	Parents                       []string
	AuthorName, AuthorEmail       string
	AuthorDate                    time.Time
	CommitterName, CommitterEmail string
	CommitterDate                 time.Time
}

type wireSignature struct {
	Name  string    `json:"name"`
	Email string    `json:"email"`
	Date  timestamp `json:"date"`
}

// GetCommit fetches one commit by its SHA.
func (c *Client) GetCommit(ctx context.Context, repoID, sha string) (*Commit, error) {
	if !shaRE.MatchString(sha) {
		return nil, fmt.Errorf("ado: invalid commit id %q", sha)
	}
	u, err := c.repoURL(repoID, "commits", sha)
	if err != nil {
		return nil, err
	}
	var out struct {
		ID        string        `json:"commitId"`
		TreeID    string        `json:"treeId"`
		Parents   []string      `json:"parents"`
		Author    wireSignature `json:"author"`
		Committer wireSignature `json:"committer"`
	}
	if _, err := c.get(ctx, u, nil, &out); err != nil {
		return nil, fmt.Errorf("ado: get commit %s: %w", sha, err)
	}
	return &Commit{
		ID: out.ID, TreeID: out.TreeID, Parents: out.Parents,
		AuthorName: out.Author.Name, AuthorEmail: out.Author.Email, AuthorDate: out.Author.Date.Time,
		CommitterName: out.Committer.Name, CommitterEmail: out.Committer.Email, CommitterDate: out.Committer.Date.Time,
	}, nil
}
