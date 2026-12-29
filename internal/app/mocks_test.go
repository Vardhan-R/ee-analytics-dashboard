package app_test

// Synthetic mock services for the end-to-end collector tests. Every name, id and address is invented.

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// handlerTransport serves requests from an http.Handler without a network (lets the ADO client keep its
// real https://dev.azure.com/… URLs).
type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	res := rec.Result()
	res.Request = r
	return res, nil
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func guid(key string) string {
	h := fmt.Sprintf("%032x", []byte(fmt.Sprintf("%-16.16s", key)))
	return fmt.Sprintf("%s-%s-%s-%s-%s", h[0:8], h[8:12], h[12:16], h[16:20], h[20:32])
}

// ---------------------------------------------------------------- Microsoft Graph

type mockGraph struct {
	mu      sync.Mutex
	reports map[string][]string // manager id → report ids
	users   map[string]map[string]any
	calls   int
}

func newMockGraph() *mockGraph {
	return &mockGraph{reports: map[string][]string{}, users: map[string]map[string]any{}}
}

func (g *mockGraph) add(key, name, title, manager string) string {
	id := guid("person:" + key)
	g.users[id] = map[string]any{"@odata.type": "#microsoft.graph.user", "id": id, "displayName": name, "jobTitle": title,
		"mail": key + "@example.test", "userPrincipalName": key + "@example.test", "accountEnabled": true, "userType": "Member"}
	if manager != "" {
		g.reports[guid("person:"+manager)] = append(g.reports[guid("person:"+manager)], id)
	}
	return id
}

func (g *mockGraph) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls++
	if r.Method != http.MethodGet {
		http.Error(w, "read-only mock", http.StatusMethodNotAllowed)
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) < 3 || parts[1] != "users" {
		http.NotFound(w, r)
		return
	}
	id, _ := url.PathUnescape(parts[2])
	u, ok := g.users[id]
	if !ok {
		for _, cand := range g.users {
			if strings.EqualFold(cand["mail"].(string), id) {
				u, ok = cand, true
			}
		}
	}
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]any{"error": map[string]any{"code": "Request_ResourceNotFound"}})
		return
	}
	if len(parts) == 3 {
		writeJSON(w, u)
		return
	}
	var out []map[string]any
	for _, rid := range g.reports[u["id"].(string)] {
		out = append(out, g.users[rid])
	}
	writeJSON(w, map[string]any{"value": out})
}

// ---------------------------------------------------------------- Azure DevOps

type mIter struct {
	ID      int
	At      time.Time
	Src     string
	Changes [][3]string // path, changeType, objectId
}

type mThread struct {
	ID        int64
	At        time.Time
	Type      string // "" human, "VoteUpdate", "RefUpdate"
	Author    string // identity key
	Vote      int
	Iter      int
	Replies   []string // identity keys replying later
	UpdatedAt time.Time
}

type mPR struct {
	ID                    int64
	Status                string
	Created               time.Time
	Closed                *time.Time
	Target, Strategy      string
	Creator               string
	MergeSHA, SrcSHA, Tgt string
	Reviewers             map[string]int
	Iters                 []mIter
	Threads               []mThread
}

type mRepo struct {
	ID, Name, Default, Remote string
	Disabled                  bool
	PRs                       []*mPR
}

type mBuild struct {
	ID                                   int64
	Def, Reason, Result, Branch, Version string
	Finish                               time.Time
	PR                                   int64
	Files                                map[string][]byte // nil = no artifact published
}

type mockADO struct {
	mu          sync.Mutex
	builds      map[string][]mBuild // repo id → builds
	repos       []*mRepo
	people      map[string]string // identity key → entra object id ("" = unresolvable)
	calls       map[string]int
	failThreads map[int64]int // PR id → number of 500 responses still to serve
	down        bool
	failBuilds  bool                // the pipeline API answers 500
	commits     map[string][]string // sha → parents (for GetCommit)
}

func newMockADO() *mockADO {
	return &mockADO{people: map[string]string{}, calls: map[string]int{}, failThreads: map[int64]int{}, commits: map[string][]string{},
		builds: map[string][]mBuild{}}
}

func (a *mockADO) ident(key string) map[string]any {
	return map[string]any{"id": guid("ado:" + key), "displayName": "Display " + key, "uniqueName": key + "@example.test"}
}

func adoTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.0000000Z") }

func (a *mockADO) prJSON(repo *mRepo, p *mPR) map[string]any {
	out := map[string]any{"pullRequestId": p.ID, "status": p.Status, "isDraft": false, "creationDate": adoTime(p.Created),
		"title": "CONFIDENTIAL TITLE", "description": "CONFIDENTIAL DESCRIPTION",
		"sourceRefName": fmt.Sprintf("refs/heads/feature/%d", p.ID), "targetRefName": p.Target, "mergeStatus": "succeeded",
		"createdBy": a.ident(p.Creator), "repository": map[string]any{"id": repo.ID}, "supportsIterations": true,
		"completionOptions": map[string]any{"mergeStrategy": p.Strategy, "mergeCommitMessage": "CONFIDENTIAL MERGE MESSAGE"}}
	if p.Closed != nil {
		out["closedDate"] = adoTime(*p.Closed)
	}
	for field, sha := range map[string]string{"lastMergeCommit": p.MergeSHA, "lastMergeSourceCommit": p.SrcSHA, "lastMergeTargetCommit": p.Tgt} {
		if sha != "" {
			out[field] = map[string]any{"commitId": sha}
		}
	}
	keys := make([]string, 0, len(p.Reviewers))
	for k := range p.Reviewers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var revs []map[string]any
	for _, k := range keys {
		rv := a.ident(k)
		rv["vote"] = p.Reviewers[k]
		revs = append(revs, rv)
	}
	out["reviewers"] = revs
	return out
}

func (a *mockADO) threadJSON(t mThread) map[string]any {
	out := map[string]any{"id": t.ID, "publishedDate": adoTime(t.At), "lastUpdatedDate": adoTime(t.At), "isDeleted": false}
	if !t.UpdatedAt.IsZero() {
		out["lastUpdatedDate"] = adoTime(t.UpdatedAt)
	}
	switch t.Type {
	case "":
		comments := []map[string]any{{"id": 1, "parentCommentId": 0, "author": a.ident(t.Author), "commentType": "text",
			"publishedDate": adoTime(t.At), "lastUpdatedDate": adoTime(t.At), "content": "CONFIDENTIAL COMMENT BODY"}}
		for i, r := range t.Replies {
			at := t.At.Add(time.Duration(i+1) * time.Hour)
			if !t.UpdatedAt.IsZero() {
				at = t.UpdatedAt
			}
			comments = append(comments, map[string]any{"id": i + 2, "parentCommentId": 1, "author": a.ident(r), "commentType": "text",
				"publishedDate": adoTime(at), "lastUpdatedDate": adoTime(at), "content": "CONFIDENTIAL REPLY"})
		}
		out["comments"] = comments
		out["status"] = "active"
		if t.Iter > 0 {
			out["threadContext"] = map[string]any{"filePath": "/src/a.go"}
			out["pullRequestThreadContext"] = map[string]any{"iterationContext": map[string]any{"firstComparingIteration": t.Iter, "secondComparingIteration": t.Iter}}
		}
	case "VoteUpdate":
		out["comments"] = []map[string]any{{"id": 1, "parentCommentId": 0, "author": a.ident(t.Author), "commentType": "system", "publishedDate": adoTime(t.At), "content": "voted"}}
		out["properties"] = map[string]any{"CodeReviewThreadType": map[string]any{"$type": "System.String", "$value": "VoteUpdate"},
			"CodeReviewVoteResult": map[string]any{"$type": "System.String", "$value": strconv.Itoa(t.Vote)}, "CodeReviewVotedByIdentity": map[string]any{"$value": "1"}}
		out["identities"] = map[string]any{"1": a.ident(t.Author)}
	default:
		out["comments"] = []map[string]any{{"id": 1, "parentCommentId": 0, "author": a.ident(t.Author), "commentType": "system", "publishedDate": adoTime(t.At), "content": "pushed"}}
		out["properties"] = map[string]any{"CodeReviewThreadType": map[string]any{"$value": t.Type}}
	}
	return out
}

var reADO = regexp.MustCompile(`(?i)/_apis/(.+)$`)

func (a *mockADO) repo(id string) *mRepo {
	for _, r := range a.repos {
		if strings.EqualFold(r.ID, id) {
			return r
		}
	}
	return nil
}

func (a *mockADO) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method != http.MethodGet {
		http.Error(w, "read-only mock: mutation attempted", http.StatusMethodNotAllowed)
		a.calls["MUTATION"]++
		return
	}
	if a.down {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	m := reADO.FindStringSubmatch(r.URL.Path)
	if m == nil {
		http.NotFound(w, r)
		return
	}
	seg := strings.Split(strings.Trim(m[1], "/"), "/")
	q := r.URL.Query()
	low := func(i int) string {
		if i < len(seg) {
			return strings.ToLower(seg[i])
		}
		return ""
	}
	switch {
	case low(0) == "connectiondata":
		writeJSON(w, map[string]any{"authenticatedUser": map[string]any{"id": guid("ado:svc"), "providerDisplayName": "Service"}})
	case low(0) == "identities":
		a.calls["identities"]++
		var out []any
		for _, id := range strings.Split(q.Get("identityIds"), ",") {
			found := false
			for key, entra := range a.people {
				if guid("ado:"+key) == strings.ToLower(id) && entra != "" {
					out = append(out, map[string]any{"id": id, "descriptor": "Microsoft.IdentityModel.Claims.ClaimsIdentity;tenant-0001\\" + key + "@example.test",
						"providerDisplayName": "Display " + key, "isActive": true,
						"properties": map[string]any{"Mail": map[string]any{"$value": key + "@example.test"}, "Account": map[string]any{"$value": key + "@example.test"},
							"SchemaClassName": map[string]any{"$value": "User"},
							"http://schemas.microsoft.com/identity/claims/objectidentifier": map[string]any{"$value": entra}}})
					found = true
				}
			}
			if !found {
				out = append(out, nil)
			}
		}
		writeJSON(w, map[string]any{"value": out})
	case low(0) == "build" && low(1) == "builds" && len(seg) == 2:
		a.calls["builds"]++
		if a.failBuilds {
			http.Error(w, "pipeline service unavailable", http.StatusInternalServerError)
			return
		}
		out := []map[string]any{}
		for _, b := range a.builds[strings.ToLower(q.Get("repositoryId"))] {
			item := map[string]any{"id": b.ID, "buildNumber": fmt.Sprint(b.ID), "status": "completed", "result": b.Result, "reason": b.Reason,
				"sourceBranch": b.Branch, "sourceVersion": b.Version, "finishTime": adoTime(b.Finish), "startTime": adoTime(b.Finish.Add(-time.Minute)),
				"definition": map[string]any{"id": 7, "name": b.Def}, "repository": map[string]any{"id": q.Get("repositoryId")}}
			if b.PR != 0 {
				item["triggerInfo"] = map[string]any{"pr.number": fmt.Sprint(b.PR)}
			}
			out = append(out, item)
		}
		writeJSON(w, map[string]any{"count": len(out), "value": out})
	case low(0) == "build" && low(1) == "builds" && len(seg) == 4 && low(3) == "artifacts":
		id, _ := strconv.ParseInt(seg[2], 10, 64)
		out := []map[string]any{}
		for _, list := range a.builds {
			for _, b := range list {
				if b.ID == id && b.Files != nil {
					out = append(out, map[string]any{"id": 1, "name": "veracode-sast-scan-results",
						"resource": map[string]any{"type": "Container", "data": fmt.Sprintf("#/%d/veracode-sast-scan-results", 100000+id)}})
				}
			}
		}
		writeJSON(w, map[string]any{"count": len(out), "value": out})
	case low(0) == "resources" && low(1) == "containers" && len(seg) == 3:
		cid, _ := strconv.ParseInt(seg[2], 10, 64)
		path := q.Get("itemPath")
		for _, list := range a.builds {
			for _, b := range list {
				if b.ID != cid-100000 {
					continue
				}
				if data, ok := b.Files[strings.TrimPrefix(path, "veracode-sast-scan-results/")]; ok && strings.Contains(path, "/") {
					a.calls["artifact-file"]++
					var buf bytes.Buffer
					zw := gzip.NewWriter(&buf)
					zw.Write(data)
					zw.Close()
					w.Header().Set("Content-Type", "application/octet-stream")
					w.Write(buf.Bytes()) // stored gzip-compressed, no Content-Encoding header (as observed live)
					return
				}
				items := []map[string]any{{"itemType": "folder", "path": "veracode-sast-scan-results"}}
				for name, data := range b.Files {
					items = append(items, map[string]any{"itemType": "file", "path": "veracode-sast-scan-results/" + name, "fileLength": len(data)})
				}
				writeJSON(w, map[string]any{"count": len(items), "value": items})
				return
			}
		}
		http.NotFound(w, r)
	case low(0) == "git" && low(1) == "repositories" && len(seg) == 2:
		a.calls["repos"]++
		var out []map[string]any
		for _, rp := range a.repos {
			item := map[string]any{"id": rp.ID, "name": rp.Name, "size": 1000, "isDisabled": rp.Disabled, "project": map[string]any{"id": "proj-1", "name": "Fixture"},
				"remoteUrl": rp.Remote, "webUrl": "https://dev.azure.com/fixture/Fixture/_git/" + rp.Name}
			if rp.Default != "" {
				item["defaultBranch"] = rp.Default
			}
			out = append(out, item)
		}
		writeJSON(w, map[string]any{"count": len(out), "value": out})
	case low(0) == "git" && low(1) == "repositories" && len(seg) >= 4:
		rp := a.repo(seg[2])
		if rp == nil {
			http.NotFound(w, r)
			return
		}
		switch {
		case low(3) == "commits" && len(seg) == 5:
			parents, ok := a.commits[strings.ToLower(seg[4])]
			if !ok {
				http.NotFound(w, r)
				return
			}
			writeJSON(w, map[string]any{"commitId": seg[4], "treeId": "t", "parents": parents,
				"author":    map[string]any{"name": "x", "email": "x@example.test", "date": adoTime(time.Now())},
				"committer": map[string]any{"name": "x", "email": "x@example.test", "date": adoTime(time.Now())}})
		case low(3) == "pullrequests" && len(seg) == 4:
			a.calls["prlist:"+rp.Name]++
			status := q.Get("searchCriteria.status")
			var minT, maxT time.Time
			if v := q.Get("searchCriteria.minTime"); v != "" {
				minT, _ = time.Parse(time.RFC3339, v)
			}
			if v := q.Get("searchCriteria.maxTime"); v != "" {
				maxT, _ = time.Parse(time.RFC3339, v)
			}
			byClosed := q.Get("searchCriteria.queryTimeRangeType") == "closed"
			var match []*mPR
			for _, p := range rp.PRs {
				if status != "" && status != "all" && p.Status != status {
					continue
				}
				at := p.Created
				if byClosed {
					if p.Closed == nil {
						continue
					}
					at = *p.Closed
				}
				if (!minT.IsZero() && at.Before(minT)) || (!maxT.IsZero() && at.After(maxT)) {
					continue
				}
				match = append(match, p)
			}
			sort.Slice(match, func(i, j int) bool { return match[i].Created.After(match[j].Created) })
			top, _ := strconv.Atoi(q.Get("$top"))
			skip, _ := strconv.Atoi(q.Get("$skip"))
			if top <= 0 {
				top = 100
			}
			var out []map[string]any
			for i := skip; i < len(match) && i < skip+top; i++ {
				out = append(out, a.prJSON(rp, match[i]))
			}
			writeJSON(w, map[string]any{"count": len(out), "value": out})
		case low(3) == "pullrequests" && len(seg) >= 5:
			id, _ := strconv.ParseInt(seg[4], 10, 64)
			var pr *mPR
			for _, p := range rp.PRs {
				if p.ID == id {
					pr = p
				}
			}
			if pr == nil {
				http.NotFound(w, r)
				return
			}
			switch {
			case len(seg) == 5:
				a.calls["pr-single"]++
				full := a.prJSON(rp, pr)
				if pr.Status == "completed" {
					full["closedBy"] = a.ident("mgr") // only the single-PR read carries the completing actor
				}
				writeJSON(w, full)
			case low(5) == "iterations" && len(seg) == 6:
				a.calls[fmt.Sprintf("iterations:%d", id)]++
				var out []map[string]any
				for _, it := range pr.Iters {
					out = append(out, map[string]any{"id": it.ID, "createdDate": adoTime(it.At), "updatedDate": adoTime(it.At), "reason": "push",
						"sourceRefCommit": map[string]any{"commitId": it.Src}, "targetRefCommit": map[string]any{"commitId": pr.Tgt},
						"commonRefCommit": map[string]any{"commitId": pr.Tgt}, "author": a.ident(pr.Creator)})
				}
				writeJSON(w, map[string]any{"count": len(out), "value": out})
			case low(5) == "iterations" && len(seg) == 8 && low(7) == "changes":
				n, _ := strconv.Atoi(seg[6])
				a.calls["changes"]++
				var entries []map[string]any
				for _, it := range pr.Iters {
					if it.ID == n {
						for i, c := range it.Changes {
							entries = append(entries, map[string]any{"changeId": i + 1, "changeTrackingId": i + 1, "changeType": c[1],
								"item": map[string]any{"path": c[0], "objectId": c[2]}})
						}
					}
				}
				writeJSON(w, map[string]any{"changeEntries": entries, "nextSkip": 0, "nextTop": 0})
			case low(5) == "threads":
				a.calls[fmt.Sprintf("threads:%d", id)]++
				if a.failThreads[id] > 0 {
					a.failThreads[id]--
					http.Error(w, "transient failure", http.StatusInternalServerError)
					return
				}
				var out []map[string]any
				for _, t := range pr.Threads {
					out = append(out, a.threadJSON(t))
				}
				writeJSON(w, map[string]any{"count": len(out), "value": out})
			default:
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

// ---------------------------------------------------------------- JIRA Cloud

type mChange struct {
	ID                               string
	At                               time.Time
	Field, FieldID, From, To, FS, TS string
}

type mIssue struct {
	ID, Key, Project, Type, Status string
	Created, Updated               time.Time
	Labels                         []string
	Modules                        []string // nil = field omitted from the response
	Auto                           string
	Changes                        []mChange
	Deleted                        bool
}

type mockJira struct {
	mu          sync.Mutex
	issues      []*mIssue
	projects    [][3]string // id, key, name
	hidden      map[string]bool
	pageSize    int
	tz          *time.Location
	down        bool
	expireOnce  bool // next token-carrying search page answers 400 once
	searches    int
	bulkCalls   int
	mutations   int
	lastJQL     []string
	statusNames map[string][2]string
}

func newMockJira() *mockJira {
	loc, _ := time.LoadLocation("America/New_York")
	return &mockJira{hidden: map[string]bool{}, pageSize: 2, tz: loc,
		statusNames: map[string][2]string{"1": {"Open", "new"}, "3": {"In Progress", "indeterminate"}, "4": {"QA Review", "indeterminate"}, "5": {"Closed", "done"}}}
}

func (j *mockJira) jtime(t time.Time) string {
	return t.In(j.tz).Format("2006-01-02T15:04:05.000-0700")
}

var (
	reQuoted  = regexp.MustCompile(`(created|updated)\s*(>=|<)\s*"([^"]+)"`)
	reProject = regexp.MustCompile(`project\s*=\s*"?([A-Za-z0-9]+)"?`)
	reIDIn    = regexp.MustCompile(`id\s+in\s*\(([^)]*)\)`)
	reTypeIn  = regexp.MustCompile(`issuetype\s+in\s*\(([^)]*)\)`)
)

func (j *mockJira) search(jql string) []*mIssue {
	var out []*mIssue
	type bound struct {
		field, op string
		at        time.Time
	}
	var bounds []bound
	for _, m := range reQuoted.FindAllStringSubmatch(jql, -1) {
		t, err := time.ParseInLocation("2006-01-02 15:04", m[3], j.tz) // JQL literals are in the account time zone
		if err != nil {
			panic("mock jira: bad date literal " + m[3])
		}
		bounds = append(bounds, bound{m[1], m[2], t})
	}
	project := ""
	if m := reProject.FindStringSubmatch(jql); m != nil {
		project = m[1]
	}
	var ids map[string]bool
	if m := reIDIn.FindStringSubmatch(jql); m != nil {
		ids = map[string]bool{}
		for _, id := range strings.Split(m[1], ",") {
			ids[strings.TrimSpace(id)] = true
		}
	}
	types := map[string]bool{}
	switch {
	case strings.Contains(jql, "issuetype = Bug"):
		types["Bug"] = true
	case reTypeIn.MatchString(jql):
		for _, t := range strings.Split(reTypeIn.FindStringSubmatch(jql)[1], ",") {
			types[strings.Trim(strings.TrimSpace(t), `"`)] = true
		}
	}
	for _, is := range j.issues {
		if is.Deleted || j.hidden[is.Project] {
			continue
		}
		if len(types) > 0 && !types[is.Type] {
			continue
		}
		if project != "" && is.Project != project {
			key := ""
			for _, p := range j.projects {
				if p[0] == is.Project {
					key = p[1]
				}
			}
			if key != project {
				continue
			}
		}
		if ids != nil && !ids[is.ID] {
			continue
		}
		ok := true
		for _, b := range bounds {
			at := is.Created
			if b.field == "updated" {
				at = is.Updated
			}
			if (b.op == ">=" && at.Before(b.at)) || (b.op == "<" && !at.Before(b.at)) {
				ok = false
			}
		}
		if ok {
			out = append(out, is)
		}
	}
	sort.SliceStable(out, func(a, b int) bool {
		if strings.Contains(jql, "ORDER BY created ASC") && !out[a].Created.Equal(out[b].Created) {
			return out[a].Created.Before(out[b].Created)
		}
		return out[a].ID < out[b].ID
	})
	return out
}

func (j *mockJira) issueJSON(is *mIssue, fields []string) map[string]any {
	st := j.statusNames[is.Status]
	f := map[string]any{"project": map[string]any{"id": is.Project}, "issuetype": map[string]any{"id": "t-" + is.Type, "name": is.Type},
		"status":  map[string]any{"id": is.Status, "name": st[0], "statusCategory": map[string]any{"key": st[1]}},
		"summary": "CONFIDENTIAL SUMMARY",
		"created": j.jtime(is.Created), "updated": j.jtime(is.Updated), "resolution": nil, "resolutiondate": nil,
		"priority": map[string]any{"id": "2", "name": "High"}, "labels": is.Labels, "assignee": nil}
	for _, p := range j.projects {
		if p[0] == is.Project {
			f["project"] = map[string]any{"id": p[0], "key": p[1]}
		}
	}
	for _, name := range fields {
		switch name {
		case "customfield_101":
			if is.Modules != nil {
				opts := []map[string]any{}
				for _, m := range is.Modules {
					opts = append(opts, map[string]any{"id": m, "value": "MODULE-" + m})
				}
				f[name] = opts
			}
		case "customfield_102":
			if is.Auto == "" {
				f[name] = nil
			} else {
				f[name] = map[string]any{"id": is.Auto, "value": "Auto " + is.Auto}
			}
		}
	}
	if is.Labels == nil {
		f["labels"] = []string{}
	}
	return map[string]any{"id": is.ID, "key": is.Key, "fields": f}
}

func (j *mockJira) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.down {
		http.Error(w, "jira unavailable", http.StatusServiceUnavailable)
		return
	}
	path := r.URL.Path
	read := r.Method == http.MethodGet || (r.Method == http.MethodPost && (strings.HasSuffix(path, "/search/jql") ||
		strings.HasSuffix(path, "/search/approximate-count") || strings.HasSuffix(path, "/changelog/bulkfetch")))
	if !read {
		j.mutations++
		http.Error(w, "read-only mock: mutation attempted", http.StatusMethodNotAllowed)
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch {
	case path == "/rest/api/3/serverInfo":
		writeJSON(w, map[string]any{"deploymentType": "Cloud", "version": "1001.0.0", "baseUrl": "http://" + r.Host})
	case path == "/rest/api/3/myself":
		writeJSON(w, map[string]any{"accountId": "acct-1", "displayName": "Collector", "timeZone": j.tz.String()})
	case path == "/rest/api/3/project/search":
		var vals []map[string]any
		for _, p := range j.projects {
			if !j.hidden[p[0]] {
				vals = append(vals, map[string]any{"id": p[0], "key": p[1], "name": p[2], "projectTypeKey": "software", "style": "classic"})
			}
		}
		writeJSON(w, map[string]any{"values": vals, "total": len(vals), "isLast": true})
	case strings.HasPrefix(path, "/rest/api/3/project/"):
		key := strings.TrimPrefix(path, "/rest/api/3/project/")
		for _, p := range j.projects {
			if (p[0] == key || strings.EqualFold(p[1], key)) && !j.hidden[p[0]] {
				writeJSON(w, map[string]any{"id": p[0], "key": p[1], "name": p[2], "projectTypeKey": "software", "style": "classic"})
				return
			}
		}
		http.NotFound(w, r)
	case path == "/rest/api/3/status":
		var out []map[string]any
		for id, s := range j.statusNames {
			out = append(out, map[string]any{"id": id, "name": s[0], "statusCategory": map[string]any{"key": s[1]}})
		}
		writeJSON(w, out)
	case path == "/rest/api/3/resolution":
		writeJSON(w, []map[string]any{{"id": "10000", "name": "Done"}, {"id": "10002", "name": "Duplicate"}})
	case path == "/rest/api/3/field":
		writeJSON(w, []map[string]any{{"id": "customfield_101", "name": "Module", "custom": true}, {"id": "customfield_102", "name": "Automated", "custom": true}})
	case strings.HasPrefix(path, "/rest/api/3/issue/") && !strings.Contains(strings.TrimPrefix(path, "/rest/api/3/issue/"), "/"):
		id := strings.TrimPrefix(path, "/rest/api/3/issue/")
		for _, is := range j.issues {
			if (is.ID == id || is.Key == id) && !is.Deleted && !j.hidden[is.Project] {
				writeJSON(w, j.issueJSON(is, strings.Split(r.URL.Query().Get("fields"), ",")))
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		writeJSON(w, map[string]any{"errorMessages": []string{"Issue does not exist or you do not have permission to see it."}})
	case path == "/rest/api/3/search/approximate-count":
		jql, _ := body["jql"].(string)
		writeJSON(w, map[string]any{"count": len(j.search(jql))})
	case path == "/rest/api/3/search/jql":
		j.searches++
		jql, _ := body["jql"].(string)
		j.lastJQL = append(j.lastJQL, jql)
		token, _ := body["nextPageToken"].(string)
		if token != "" && j.expireOnce {
			j.expireOnce = false
			w.WriteHeader(http.StatusBadRequest)
			writeJSON(w, map[string]any{"errorMessages": []string{"The provided next page token is invalid or expired."}})
			return
		}
		var fields []string
		if fs, ok := body["fields"].([]any); ok {
			for _, f := range fs {
				fields = append(fields, fmt.Sprint(f))
			}
		}
		for _, f := range fields {
			if f == "summary" || f == "description" || f == "comment" {
				http.Error(w, "test failure: content field requested: "+f, http.StatusTeapot)
				return
			}
		}
		all := j.search(jql)
		off, _ := strconv.Atoi(token)
		end := off + j.pageSize
		if end > len(all) {
			end = len(all)
		}
		var issues []map[string]any
		for _, is := range all[off:end] {
			issues = append(issues, j.issueJSON(is, fields))
		}
		res := map[string]any{"issues": issues, "isLast": end >= len(all)}
		if end < len(all) {
			res["nextPageToken"] = strconv.Itoa(end)
		}
		writeJSON(w, res)
	case path == "/rest/api/3/changelog/bulkfetch":
		j.bulkCalls++
		want := map[string]bool{}
		if ids, ok := body["issueIdsOrKeys"].([]any); ok {
			for _, id := range ids {
				want[fmt.Sprint(id)] = true
			}
		}
		var logs []map[string]any
		for _, is := range j.issues {
			if !want[is.ID] || len(is.Changes) == 0 {
				continue
			}
			var hist []map[string]any
			for _, c := range is.Changes {
				item := map[string]any{"field": c.Field, "fieldtype": "jira", "from": c.From, "to": c.To, "fromString": c.FS, "toString": c.TS}
				if c.FieldID != "" {
					item["fieldId"] = c.FieldID
				}
				hist = append(hist, map[string]any{"id": c.ID, "created": c.At.UnixMilli(), "author": map[string]any{"accountId": "acct-9"},
					"items": []map[string]any{item, {"field": "description", "fieldId": "description", "fromString": "CONFIDENTIAL OLD TEXT", "toString": "CONFIDENTIAL NEW TEXT"}}})
			}
			logs = append(logs, map[string]any{"issueId": is.ID, "changeHistories": hist})
		}
		writeJSON(w, map[string]any{"issueChangeLogs": logs})
	default:
		http.NotFound(w, r)
	}
}

// ---------------------------------------------------------------- git fixture

type gitFixture struct {
	t   *testing.T
	dir string
}

func newGitFixture(t *testing.T) *gitFixture {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	g := &gitFixture{t: t, dir: dir}
	g.git(time.Time{}, "", "init", "--quiet", "--initial-branch=main")
	return g
}

func (g *gitFixture) git(at time.Time, author string, args ...string) string {
	g.t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = g.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0")
	if author != "" {
		stamp := at.UTC().Format(time.RFC3339)
		cmd.Env = append(cmd.Env, "GIT_AUTHOR_NAME="+author, "GIT_AUTHOR_EMAIL="+author+"@example.test", "GIT_AUTHOR_DATE="+stamp,
			"GIT_COMMITTER_NAME="+author, "GIT_COMMITTER_EMAIL="+author+"@example.test", "GIT_COMMITTER_DATE="+stamp)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		g.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func lines(n int, tag string) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "%s line %d\n", tag, i)
	}
	return b.String()
}

func (g *gitFixture) write(path, content string) {
	g.t.Helper()
	full := filepath.Join(g.dir, path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		g.t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		g.t.Fatal(err)
	}
}

// commit stages everything and commits as author at the instant; returns the SHA.
func (g *gitFixture) commit(author string, at time.Time, msg string) string {
	g.git(at, author, "add", "-A")
	g.git(at, author, "commit", "--quiet", "--allow-empty", "-m", msg)
	return g.git(time.Time{}, "", "rev-parse", "HEAD")
}
