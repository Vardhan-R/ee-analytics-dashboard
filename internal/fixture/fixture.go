// Package fixture builds SYNTHETIC source data in a database through the normal storage functions.
// It backs the offline metric tests and the labelled demo dashboard. Nothing here talks to a network
// and no real person, repository or issue is represented: every name and address is invented under the
// reserved example.test domain.
package fixture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/storage"
)

// World is a synthetic source landscape being written to a store.
type World struct {
	Ctx    context.Context
	St     *storage.Store
	Org    string
	Site   string
	Tenant string
	At     time.Time // observation time stamped on everything

	people  []storage.Person
	keys    []string       // key of each person, parallel to people
	byKey   map[string]int // key → index in people
	repos   map[string]int64
	adoIDs  map[string]int64
	gitIDs  map[string]int64
	prIDs   map[string]int64
	nextThr int64
}

// New starts a world observed at the given instant.
func New(ctx context.Context, st *storage.Store, at time.Time) *World {
	return &World{Ctx: ctx, St: st, Org: "fixture-org", Site: "https://jira.example.test", Tenant: "fixture-tenant", At: at.UTC(),
		byKey: map[string]int{}, repos: map[string]int64{}, adoIDs: map[string]int64{}, gitIDs: map[string]int64{}, prIDs: map[string]int64{}, nextThr: 1000}
}

// ObjectID is the deterministic synthetic Entra object id of a key.
func ObjectID(key string) string {
	sum := sha256.Sum256([]byte("person:" + key))
	h := hex.EncodeToString(sum[:16])
	return fmt.Sprintf("%s-%s-4%s-8%s-%s", h[0:8], h[8:12], h[13:16], h[17:20], h[20:32])
}

// Email is the synthetic address of a key.
func Email(key string) string { return strings.ToLower(key) + "@example.test" }

func (w *World) must(err error) {
	if err != nil {
		panic(fmt.Sprintf("fixture: %v", err))
	}
}

// Person adds someone to the hierarchy; the first person is the root. managerKey "" only for the root.
func (w *World) Person(key, name, title, managerKey string) {
	p := storage.Person{ObjectID: ObjectID(key), DisplayName: name, JobTitle: title, Mail: Email(key), UPN: Email(key), UserType: "Member"}
	if managerKey != "" {
		mi, ok := w.byKey[managerKey]
		if !ok {
			panic("fixture: unknown manager " + managerKey)
		}
		p.ManagerObjectID = w.people[mi].ObjectID
		p.Depth = w.people[mi].Depth + 1
	}
	w.byKey[key] = len(w.people)
	w.people = append(w.people, p)
	w.keys = append(w.keys, key)
}

// SetMail overrides a person's mail/UPN (to build shared or changed addresses).
func (w *World) SetMail(key, mail string) {
	i := w.byKey[key]
	w.people[i].Mail, w.people[i].UPN = mail, mail
}

// MovePerson changes a person's manager (membership change between snapshots).
func (w *World) MovePerson(key, managerKey string) {
	i, mi := w.byKey[key], w.byKey[managerKey]
	w.people[i].ManagerObjectID = w.people[mi].ObjectID
	w.people[i].Depth = w.people[mi].Depth + 1
}

// RemovePerson drops someone from later snapshots (they left the subtree).
func (w *World) RemovePerson(key string) {
	i := w.byKey[key]
	w.people = append(w.people[:i], w.people[i+1:]...)
	w.keys = append(w.keys[:i], w.keys[i+1:]...)
	w.byKey = map[string]int{}
	for j, k := range w.keys {
		w.byKey[k] = j
	}
}

// Snapshot stores the current hierarchy as an organisation snapshot taken at the given instant.
func (w *World) Snapshot(takenAt time.Time, complete bool) int64 {
	ordered := append([]storage.Person(nil), w.people...)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Depth < ordered[j].Depth })
	var id int64
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		var err error
		id, err = storage.SaveOrgSnapshot(w.Ctx, tx, w.Tenant, ordered, complete, nil, takenAt, 0)
		return err
	}))
	return id
}

// Repo adds a repository (defaultRef "" = empty repository).
func (w *World) Repo(name, defaultRef string) int64 {
	status := "ACTIVE"
	if defaultRef == "" {
		status = "EMPTY"
	}
	var id int64
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		var err error
		id, err = storage.UpsertRepo(w.Ctx, tx, storage.Repo{Org: w.Org, ProjectID: "proj-1", ProjectName: "Fixture", ADORepoID: "repo-" + name,
			Name: name, DefaultRef: defaultRef, WebURL: "https://ado.example.test/Fixture/_git/" + name,
			RemoteURL: "https://ado.example.test/Fixture/_git/" + name, Status: status}, w.At)
		return err
	}))
	w.repos[name] = id
	return id
}

// RepoID returns a repository id.
func (w *World) RepoID(name string) int64 {
	id, ok := w.repos[name]
	if !ok {
		panic("fixture: unknown repo " + name)
	}
	return id
}

// ContributionBranch sets the contribution branch of a repository (inferred since inception).
func (w *World) ContributionBranch(repo, ref string) {
	_, err := w.St.Pool.Exec(w.Ctx, `INSERT INTO contribution_branch (repo_id, ref, origin, reason, created_by) VALUES ($1,$2,'inferred','fixture','fixture')`,
		w.RepoID(repo), ref)
	w.must(err)
}

// Identity kinds for ADO actors.
const (
	Matched   = "matched"   // resolved to the person's Entra object id
	Outside   = "outside"   // resolved to an Entra object id that is not in the tree
	Unmatched = "unmatched" // not resolvable
	Bot       = "bot"
	EmailOnly = "email" // unresolved, but the unique name equals the person's address
)

// ADO returns (creating on first use) the ADO identity of a key.
func (w *World) ADO(key, kind string) int64 {
	if id, ok := w.adoIDs[key]; ok {
		return id
	}
	name := key
	if i, ok := w.byKey[key]; ok {
		name = w.people[i].DisplayName
	}
	ident := storage.Identity{Source: "ado", Scope: w.Org, ExternalID: "ado-" + strings.ToLower(key), DisplayName: name, UniqueName: Email(key), SeenAt: w.At}
	if kind == Bot {
		ident.DisplayName = "Project Collection Build Service (fixture)"
	}
	id, err := storage.UpsertIdentity(w.Ctx, w.St.Pool, ident)
	w.must(err)
	res := storage.ResolvedIdentity{ExternalID: ident.ExternalID, Found: true, Mail: Email(key), DisplayName: ident.DisplayName}
	switch kind {
	case Matched:
		res.EntraObjectID, res.TenantID = ObjectID(key), w.Tenant
	case Outside:
		res.EntraObjectID, res.TenantID = ObjectID("outside:"+key), w.Tenant
	case Unmatched:
		res.Found = false
		res.Mail = ""
		_, err = w.St.Pool.Exec(w.Ctx, `UPDATE identity SET unique_name = $2 WHERE id = $1`, id, key+"@elsewhere.test")
		w.must(err)
	case EmailOnly, Bot:
		res.Found = false
	}
	w.must(storage.SaveResolvedIdentity(w.Ctx, w.St.Pool, w.Org, res, w.At))
	w.adoIDs[key] = id
	return id
}

// Git returns the git author identity of a key (matched to people only through the e-mail address).
func (w *World) Git(key string) int64 { return w.GitEmail(key, Email(key)) }

// GitEmail returns a git author identity with an explicit address.
func (w *World) GitEmail(name, email string) int64 {
	if id, ok := w.gitIDs[email]; ok {
		return id
	}
	id, err := storage.UpsertIdentity(w.Ctx, w.St.Pool, storage.Identity{Source: "git", ExternalID: strings.ToLower(email), DisplayName: name,
		UniqueName: email, SeenAt: w.At})
	w.must(err)
	w.gitIDs[email] = id
	return id
}

// SHA derives a deterministic 40-hex commit id from a label.
func SHA(label string) string {
	sum := sha256.Sum256([]byte("sha:" + label))
	return hex.EncodeToString(sum[:20])
}

// File is one changed file of a synthetic diff.
func File(path string, added, removed int64) storage.FileStat {
	return storage.FileStat{Path: path, ChangeType: "M", Added: added, Removed: removed}
}

// Binary is a binary file change.
func Binary(path string) storage.FileStat {
	return storage.FileStat{Path: path, ChangeType: "M", Binary: true}
}

// CommitSpec describes a commit on a repository branch (the integration branch counts; see storage.IntegrationRef).
type CommitSpec struct {
	Repo, Label string // Label → SHA
	AuthorEmail string // "" = Email(Author)
	Author      string // person key or free name
	At          time.Time
	Merge       bool               // two parents
	Files       []storage.FileStat // nil with NoStat = line statistics unavailable
	NoStat      bool
	Ref         string // default: the repository default ref ("refs/heads/main")
}

// Commit stores a commit, its default-ref membership and its diff measurement.
func (w *World) Commit(c CommitSpec) string {
	sha := SHA(c.Repo + "/" + c.Label)
	email := c.AuthorEmail
	if email == "" {
		email = Email(c.Author)
	}
	ident := w.GitEmail(c.Author, email)
	parents := []string{SHA(c.Repo + "/parent-of-" + c.Label)}
	if c.Merge {
		parents = append(parents, SHA(c.Repo+"/second-parent-of-"+c.Label))
	}
	ref := c.Ref
	if ref == "" {
		ref = "refs/heads/main"
	}
	repoID := w.RepoID(c.Repo)
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		if err := storage.SaveCommits(w.Ctx, tx, repoID, ref, []storage.GitCommit{{SHA: sha, TreeSHA: SHA("tree:" + c.Label), Parents: parents,
			AuthorName: c.Author, AuthorEmail: email, AuthorAt: c.At, CommitterName: c.Author, CommitterEmail: email, CommitterAt: c.At,
			AuthorIdentityID: &ident}}, w.At); err != nil {
			return err
		}
		st := storage.CommitStat{SHA: sha, DiffBase: "first-parent", DiffBaseSHA: parents[0], DiffConfig: "git-numstat-v1"}
		if c.NoStat {
			st.Status, st.Reason = "UNAVAILABLE", "fixture: commit not present in the clone"
		} else {
			var a, r int64
			for _, f := range c.Files {
				if !f.Binary {
					a += f.Added
					r += f.Removed
				}
			}
			st.Status, st.Added, st.Removed, st.Files = "MEASURED", &a, &r, c.Files
		}
		return storage.SaveCommitStats(w.Ctx, tx, repoID, []storage.CommitStat{st}, w.At)
	}))
	return sha
}

// Rev is one PR iteration.
type Rev struct {
	At  time.Time
	Sig string // "" = signature unknown
	SHA string // source commit label; default derived
}

// Ev is one review event on a PR.
type Ev struct {
	Kind   string // "thread" (new discussion thread), "reply", "vote", "system", "push"
	By     string // actor key
	ByKind string // identity kind (default Matched)
	At     time.Time
	Iter   int   // iteration context of a thread (0 = none)
	Vote   int   // vote value
	Thread int64 // for replies: the thread to reply to (index among "thread" events, 1-based)
	Delete bool
}

// PRSpec describes a pull request.
type PRSpec struct {
	Repo        string
	Number      int64
	Creator     string
	CreatorKind string
	Status      string // completed | active | abandoned
	Created     time.Time
	Closed      *time.Time
	Target      string
	Strategy    string
	MergeLabel  string // commit label of the merge commit (must be a default-ref commit to count as merged)
	Revs        []Rev
	Events      []Ev
	Reviewers   map[string]int // standing votes by actor key
	LOC         *[2]int64      // added, removed (nil = not measured)
	LOCStatus   string         // default MEASURED when LOC set, else none
	NoDetail    bool           // review history unavailable
}

// T is a convenience pointer.
func T(t time.Time) *time.Time { return &t }

// PR stores a pull request with its detail.
func (w *World) PR(s PRSpec) int64 {
	kind := s.CreatorKind
	if kind == "" {
		kind = Matched
	}
	creator := w.ADO(s.Creator, kind)
	pr := storage.PullRequest{RepoID: w.RepoID(s.Repo), Number: s.Number, Status: s.Status, CreatorID: &creator, CreatedAt: s.Created,
		ClosedAt: s.Closed, SourceRef: fmt.Sprintf("refs/heads/feature/%d", s.Number), TargetRef: s.Target, MergeStatus: "succeeded",
		MergeStrategy: s.Strategy, LastMergeSourceSHA: SHA(fmt.Sprintf("%s/pr%d-source", s.Repo, s.Number)),
		LastMergeTargetSHA: SHA(fmt.Sprintf("%s/pr%d-target", s.Repo, s.Number))}
	if s.MergeLabel != "" {
		pr.LastMergeCommitSHA = SHA(s.Repo + "/" + s.MergeLabel)
	} else if s.Status == "completed" {
		pr.LastMergeCommitSHA = SHA(fmt.Sprintf("%s/pr%d-merge", s.Repo, s.Number))
	}
	keys := make([]string, 0, len(s.Reviewers))
	for k := range s.Reviewers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		pr.Reviewers = append(pr.Reviewers, storage.PRReviewer{IdentityID: w.ADO(k, Matched), Vote: s.Reviewers[k]})
	}
	var id int64
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		var err error
		id, _, err = storage.UpsertPullRequest(w.Ctx, tx, pr, w.At, storage.DetailDue{})
		if err != nil || s.NoDetail {
			return err
		}
		revs := s.Revs
		if len(revs) == 0 {
			revs = []Rev{{At: s.Created, Sig: "initial"}}
		}
		var its []storage.PRIteration
		for i, r := range revs {
			it := storage.PRIteration{ID: i + 1, CreatedAt: r.At, Reason: "push", SourceSHA: SHA(fmt.Sprintf("%s/pr%d-it%d-%s", s.Repo, s.Number, i+1, r.SHA)),
				TargetSHA: pr.LastMergeTargetSHA, CommonSHA: pr.LastMergeTargetSHA, SigStatus: "UNKNOWN"}
			if r.SHA != "" {
				it.SourceSHA = SHA(s.Repo + "/src-" + r.SHA)
			}
			if r.Sig != "" {
				sig := r.Sig
				it.ContentSig, it.SigStatus = &sig, "OK"
			}
			its = append(its, it)
		}
		var threads []storage.PRThread
		var human []int // indices of human threads in order
		for _, e := range s.Events {
			ek := e.ByKind
			if ek == "" {
				ek = Matched
			}
			var actor *int64
			if e.By != "" {
				a := w.ADO(e.By, ek)
				actor = &a
			}
			w.nextThr++
			switch e.Kind {
			case "thread":
				th := storage.PRThread{ID: w.nextThr, PublishedAt: e.At, IsDeleted: e.Delete, HasFileContext: e.Iter > 0,
					Comments: []storage.PRComment{{ID: 1, AuthorID: actor, Type: "text", PublishedAt: e.At, ContentLength: 40}}}
				if e.Iter > 0 {
					it := e.Iter
					th.IterFirst, th.IterSecond = &it, &it
				}
				threads = append(threads, th)
				human = append(human, len(threads)-1)
			case "reply":
				ti := human[len(human)-1]
				if e.Thread > 0 {
					ti = human[e.Thread-1]
				}
				th := &threads[ti]
				th.Comments = append(th.Comments, storage.PRComment{ID: len(th.Comments) + 1, ParentID: 1, AuthorID: actor, Type: "text",
					PublishedAt: e.At, IsDeleted: e.Delete, ContentLength: 12})
			case "vote":
				v := e.Vote
				threads = append(threads, storage.PRThread{ID: w.nextThr, PublishedAt: e.At, ThreadType: "VoteUpdate", VoteResult: &v, ActorID: actor,
					Comments: []storage.PRComment{{ID: 1, AuthorID: actor, Type: "system", PublishedAt: e.At}}})
			case "system":
				threads = append(threads, storage.PRThread{ID: w.nextThr, PublishedAt: e.At, ThreadType: "PolicyStatusUpdate",
					Comments: []storage.PRComment{{ID: 1, AuthorID: actor, Type: "system", PublishedAt: e.At}}})
			case "push":
				threads = append(threads, storage.PRThread{ID: w.nextThr, PublishedAt: e.At, ThreadType: "RefUpdate", ActorID: actor,
					Comments: []storage.PRComment{{ID: 1, AuthorID: actor, Type: "system", PublishedAt: e.At}}})
			}
		}
		if _, err := storage.SavePRDetail(w.Ctx, tx, id, its, threads, w.At); err != nil {
			return err
		}
		return nil
	}))
	if s.LOC != nil || s.LOCStatus != "" {
		loc := storage.PRLOC{PRID: id, Status: s.LOCStatus, DiffConfig: "git-numstat-v1", Method: "merge-commit:first-parent",
			BaseSHA: pr.LastMergeTargetSHA, HeadSHA: pr.LastMergeCommitSHA}
		if s.LOC != nil {
			a, r := s.LOC[0], s.LOC[1]
			loc.Status, loc.Added, loc.Removed = "MEASURED", &a, &r
			loc.Files = []storage.FileStat{File("src/change.go", a, r)}
		} else {
			loc.Reason = "fixture: commits unavailable"
		}
		w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error { return storage.SavePRLOC(w.Ctx, tx, loc, w.At) }))
	}
	w.prIDs[fmt.Sprintf("%s/%d", s.Repo, s.Number)] = id
	return id
}

// PRID returns the internal id of a stored PR.
func (w *World) PRID(repo string, number int64) int64 {
	return w.prIDs[fmt.Sprintf("%s/%d", repo, number)]
}

// Coverage publishes an OK coverage row for a repository stream (tests can override with status).
func (w *World) Coverage(repo, stream, status, detail string, gaps int64) {
	at := w.At
	w.must(storage.PutCoverage(w.Ctx, w.St.Pool, storage.Coverage{Source: "ado", ScopeKey: "repo:repo-" + repo, Stream: stream, Label: repo,
		Status: status, Detail: detail, DataThrough: &at, Success: status == "OK" || status == "EMPTY", At: at, Gaps: gaps}))
}

// CoverAll marks every repository's PR and commit streams as verified complete.
func (w *World) CoverAll() {
	for name := range w.repos {
		w.Coverage(name, "pull-requests", "OK", "", 0)
		w.Coverage(name, "commits", "OK", "", 0)
	}
}

// ---------------------------------------------------------------- JIRA

// Project adds a JIRA project.
func (w *World) Project(id, key, name string) {
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		existing, err := tx.Query(w.Ctx, `SELECT project_id, key, name, type_key, style FROM jira_project WHERE site = $1`, w.Site)
		if err != nil {
			return err
		}
		all, err := pgx.CollectRows(existing, func(r pgx.CollectableRow) (storage.JiraProject, error) {
			var p storage.JiraProject
			err := r.Scan(&p.ID, &p.Key, &p.Name, &p.TypeKey, &p.Style)
			return p, err
		})
		if err != nil {
			return err
		}
		all = append(all, storage.JiraProject{ID: id, Key: key, Name: name, TypeKey: "software", Style: "classic"})
		_, err = storage.SaveJiraProjects(w.Ctx, tx, w.Site, all, w.At)
		return err
	}))
}

// Statuses registers workflow statuses: id → {name, category}.
func (w *World) Statuses(defs map[string][2]string) {
	var rows [][4]string
	for id, d := range defs {
		rows = append(rows, [4]string{id, d[0], d[1], ""})
	}
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		return storage.SaveJiraMetadata(w.Ctx, tx, w.Site, rows, [][2]string{{"R-DONE", "Done"}, {"R-DUP", "Duplicate"}, {"R-WONT", "Won't Do"}}, w.At)
	}))
}

// ApproveStatuses stores an approved classification for a project.
func (w *World) ApproveStatuses(projectID string, pausing, terminal, excludedStatus, excludedResolution []string) {
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		_, err := storage.PutStatusConfig(w.Ctx, tx, storage.StatusConfigRow{Site: w.Site, ProjectID: projectID, State: "APPROVED", Origin: "fixture",
			Pausing: pausing, Terminal: terminal, ExcludedStatus: excludedStatus, ExcludedResolution: excludedResolution}, "fixture")
		return err
	}))
}

// Step is a status transition after a duration spent in the previous status.
type Step struct {
	After time.Duration
	To    string
}

// BugSpec describes a bug.
type BugSpec struct {
	ID, Key, Project string
	Created          time.Time
	Initial          string // initial status id
	Steps            []Step
	Resolution       string
	Labels           []string // nil = labels unknown
	Modules          []string // nil with NoModuleField = field absent
	NoModuleField    bool
	Priority         string
	History          string // COMPLETE (default) | TRUNCATED | MISSING
	Type             string // default "Bug"
	Scope            string // default "site-bugs"
	Updated          time.Time
	CurrentOverride  string // force a current status that disagrees with the history (malformed)
}

// Day is 24 hours.
const Day = 24 * time.Hour

// Bug stores a bug with its status history.
func (w *World) Bug(b BugSpec) {
	typ := b.Type
	if typ == "" {
		typ = "Bug"
	}
	scope := b.Scope
	if scope == "" {
		scope = "site-bugs"
	}
	hist := b.History
	if hist == "" {
		hist = "COMPLETE"
	}
	iss := storage.JiraIssue{Site: w.Site, ID: b.ID, Key: b.Key, ProjectID: b.Project, IssueTypeID: "10011", IssueTypeName: typ,
		IsBug: strings.EqualFold(typ, "Bug"), StatusID: b.Initial, ResolutionID: b.Resolution, CreatedAt: b.Created, UpdatedAt: b.Created,
		PriorityName: b.Priority, Labels: b.Labels, ModuleIDs: b.Modules, ModuleKnown: !b.NoModuleField, HistoryStatus: hist, Scope: scope}
	at := b.Created
	cur := b.Initial
	for i, s := range b.Steps {
		at = at.Add(s.After)
		iss.Changes = append(iss.Changes, storage.JiraChange{ChangelogID: fmt.Sprint(100000 + i), Seq: 0, At: at, Field: "status", From: cur, To: s.To})
		cur = s.To
	}
	iss.StatusID = cur
	if b.CurrentOverride != "" {
		iss.StatusID = b.CurrentOverride
	}
	if len(b.Steps) > 0 {
		iss.UpdatedAt = at
	}
	if !b.Updated.IsZero() {
		iss.UpdatedAt = b.Updated
	}
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		_, err := storage.SaveJiraIssue(w.Ctx, tx, iss, w.At)
		return err
	}))
}

// Modules registers module option names.
func (w *World) Modules(fieldID string, names map[string]string) {
	w.must(storage.SaveJiraOptions(w.Ctx, w.St.Pool, w.Site, fieldID, names, w.At))
}

// Test stores a QA test case observation at the given time.
func (w *World) Test(id string, modules []string, option, status string, observedAt time.Time) {
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		return storage.SaveTestCase(w.Ctx, tx, storage.TestCase{Site: w.Site, ID: id, Key: "PQ-" + id, ProjectID: "PQ", StatusID: status,
			ModuleIDs: modules, ModuleKnown: true, AutomationFieldID: "customfield_auto", OptionID: option, RawValue: option,
			CreatedAt: observedAt.Add(-Day), UpdatedAt: observedAt}, observedAt)
	}))
}

// Team stores a team with a lead and scope ids.
func (w *World) Team(key, name, leadKey string, jiraModules, qaModules []string) {
	def := storage.TeamDef{Key: key, Name: name, Provenance: "fixture"}
	if leadKey != "" {
		def.LeadObjectID = ObjectID(leadKey)
	}
	for _, m := range jiraModules {
		def.Scopes = append(def.Scopes, storage.TeamScope{Kind: "jira_module", Site: w.Site, ExternalID: m})
	}
	for _, m := range qaModules {
		def.Scopes = append(def.Scopes, storage.TeamScope{Kind: "qa_module", Site: w.Site, ExternalID: m})
	}
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(w.Ctx, `SELECT key FROM team`)
		if err != nil {
			return err
		}
		keys, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		// SaveTeams replaces the whole set: re-read existing definitions first.
		var defs []storage.TeamDef
		for _, k := range keys {
			if k == key {
				continue
			}
			var d storage.TeamDef
			var lead *string
			var id int64
			if err := tx.QueryRow(w.Ctx, `SELECT id, key, name, lead_object_id, provenance FROM team WHERE key = $1`, k).Scan(&id, &d.Key, &d.Name, &lead, &d.Provenance); err != nil {
				return err
			}
			if lead != nil {
				d.LeadObjectID = *lead
			}
			srows, err := tx.Query(w.Ctx, `SELECT kind, site, external_id FROM team_scope WHERE team_id = $1`, id)
			if err != nil {
				return err
			}
			for srows.Next() {
				var s storage.TeamScope
				if err := srows.Scan(&s.Kind, &s.Site, &s.ExternalID); err != nil {
					srows.Close()
					return err
				}
				d.Scopes = append(d.Scopes, s)
			}
			srows.Close()
			defs = append(defs, d)
		}
		return storage.SaveTeams(w.Ctx, tx, append(defs, def))
	}))
}

// Analysis stores a SonarQube analysis mapped to a repository.
func (w *World) Analysis(repo, id string, at time.Time, coverage *float64, tests *int64, passPct *float64) {
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		if err := storage.MapSonarProject(w.Ctx, tx, "sonar-fixture", "proj-"+repo, "", w.RepoID(repo), "fixture"); err != nil {
			return err
		}
		return storage.SaveSonarAnalyses(w.Ctx, tx, []storage.SonarAnalysis{{Source: "sonar-fixture", ProjectKey: "proj-" + repo, AnalysisID: id,
			AnalysedAt: at, CoveragePct: coverage, Tests: tests, TestSuccessPct: passPct}}, w.At)
	}))
}

// F64 and I64 are pointer helpers.
func F64(v float64) *float64 { return &v }

// I64 is a pointer helper.
func I64(v int64) *int64 { return &v }

// Findings stores one complete security feed observation.
func (w *World) Findings(source string, categories []string, observedAt time.Time, findings ...storage.Finding) {
	for i := range findings {
		findings[i].Source = source
	}
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error {
		return storage.SaveFindingsFeed(w.Ctx, tx, source, "org", categories, findings, true, observedAt)
	}))
}

// Scan stores CI scan evidence for a repository.
func (w *World) Scan(s storage.CIScan) {
	if s.Source == "" {
		s.Source = "veracode-pipeline-scan"
	}
	if s.EvidenceStatus == "" {
		s.EvidenceStatus = "OK"
	}
	w.must(w.St.Tx(w.Ctx, func(tx pgx.Tx) error { return storage.SaveCIScan(w.Ctx, tx, s, w.At) }))
}
