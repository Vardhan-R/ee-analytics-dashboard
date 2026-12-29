package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Context is the small dimensional data frozen with a metric run, so a dashboard page is fully
// reproducible from the derived layer.
type Context struct {
	Site             string            `json:"site"`
	SnapshotAt       *time.Time        `json:"snapshot_at,omitempty"`
	SnapshotComplete bool              `json:"snapshot_complete"`
	Notes            []string          `json:"notes,omitempty"`
	Repos            []RepoInfo        `json:"repos"`
	Teams            []TeamInfo        `json:"teams"`
	Projects         []ProjectInfo     `json:"projects"`
	Modules          map[string]string `json:"modules"` // module option id → name
	Coverage         []CoverageRow     `json:"coverage"`
	Feeds            []FeedInfo        `json:"feeds"`
	Policy           PolicyInfo        `json:"policy"`
}

// RepoInfo describes one repository and its branch rules.
type RepoInfo struct {
	ID           int64          `json:"id"`
	ADOID        string         `json:"ado_id"`
	Name         string         `json:"name"`
	Status       string         `json:"status"`
	Detail       string         `json:"detail,omitempty"`
	WebURL       string         `json:"web_url,omitempty"`
	DefaultRef   string         `json:"default_ref,omitempty"`
	Contribution []ContribInfo  `json:"contribution,omitempty"`
	Inference    *InferenceInfo `json:"inference,omitempty"`
}

// ContribInfo is one effective-dated contribution branch setting.
type ContribInfo struct {
	Ref    string     `json:"ref"`
	From   *time.Time `json:"from,omitempty"`
	To     *time.Time `json:"to,omitempty"`
	Origin string     `json:"origin"`
}

// InferenceInfo is the latest inference evidence.
type InferenceInfo struct {
	Status       string        `json:"status"`
	Ref          string        `json:"ref,omitempty"`
	Sample       int           `json:"sample"`
	Distribution []BranchCount `json:"distribution"`
	Note         string        `json:"note,omitempty"`
	Applied      bool          `json:"applied"`
}

// ScopeRef is one effective-dated mapped scope id.
type ScopeRef struct {
	ID   string     `json:"id"`
	From *time.Time `json:"from,omitempty"`
	To   *time.Time `json:"to,omitempty"`
}

// TeamInfo is a configured team with its organisation node and stable scope ids.
type TeamInfo struct {
	Key          string     `json:"key"`
	Name         string     `json:"name"`
	LeadPersonID *int64     `json:"lead_person_id,omitempty"`
	LeadNote     string     `json:"lead_note,omitempty"`
	JiraModules  []ScopeRef `json:"jira_modules,omitempty"`
	QAModules    []ScopeRef `json:"qa_modules,omitempty"`
	JiraProjects []ScopeRef `json:"jira_projects,omitempty"`
}

// ProjectInfo is a JIRA project with the state of its status classification.
type ProjectInfo struct {
	ID            string `json:"id"`
	Key           string `json:"key"`
	Name          string `json:"name"`
	Status        string `json:"status"`
	ConfigState   string `json:"config_state"` // APPROVED | PROPOSED | NONE
	ConfigVersion int    `json:"config_version,omitempty"`
}

// CoverageRow is one published source freshness row.
type CoverageRow struct {
	Source      string     `json:"source"`
	Scope       string     `json:"scope"`
	Stream      string     `json:"stream"`
	Label       string     `json:"label"`
	Status      string     `json:"status"`
	Detail      string     `json:"detail,omitempty"`
	DataThrough *time.Time `json:"data_through,omitempty"`
	LastSuccess *time.Time `json:"last_success,omitempty"`
	LastAttempt *time.Time `json:"last_attempt,omitempty"`
	Sample      *int64     `json:"sample,omitempty"`
	Gaps        int64      `json:"gaps"`
}

// FeedInfo is the latest observation of a security feed at the cutoff.
type FeedInfo struct {
	Source     string    `json:"source"`
	Scope      string    `json:"scope"`
	Categories []string  `json:"categories"`
	ObservedAt time.Time `json:"observed_at"`
	Complete   bool      `json:"complete"`
}

// PolicyInfo records the rule versions that produced the run.
type PolicyInfo struct {
	MetricsVersion    string   `json:"metrics_version"`
	CommitLOCVersion  string   `json:"commit_loc_version"`
	BotsVersion       string   `json:"bots_version"`
	OversizeThreshold int64    `json:"oversize_threshold"`
	ApprovalMinVote   int      `json:"approval_min_vote"`
	IncludeRoot       bool     `json:"include_root"`
	QALabels          []string `json:"qa_labels"`
	AutomationFieldID string   `json:"automation_field_id,omitempty"`
}

func parseIDSet(s string) []string {
	s = strings.Trim(strings.TrimSpace(s), "[]")
	if s == "" {
		return []string{}
	}
	out := []string{}
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

type projectConfig struct {
	cfg     StatusConfig
	version *int
}

func toSet(ids []string) map[string]bool {
	m := make(map[string]bool, len(ids))
	for _, id := range ids {
		m[id] = true
	}
	return m
}

// loadStatusConfigs returns the classification to use per project: the approved one, else the latest
// proposal (durations stay incomplete), else a category-based fallback (also incomplete).
func (b *builder) loadStatusConfigs(ctx context.Context, site string) (map[string]projectConfig, map[string]bool, map[string]string, error) {
	doneStatus := map[string]bool{}
	names := map[string]string{}
	srows, err := b.tx.Query(ctx, `SELECT status_id, name, category_key FROM jira_status WHERE site = $1`, site)
	if err != nil {
		return nil, nil, nil, err
	}
	for srows.Next() {
		var id, name, cat string
		if err := srows.Scan(&id, &name, &cat); err != nil {
			srows.Close()
			return nil, nil, nil, err
		}
		names[id] = name
		if cat == "done" {
			doneStatus[id] = true
		}
	}
	srows.Close()
	out := map[string]projectConfig{}
	rows, err := b.tx.Query(ctx, `
		SELECT DISTINCT ON (project_id) project_id, version, state, pausing_status_ids, terminal_status_ids, excluded_status_ids,
		       excluded_resolution_ids, approved_at
		FROM jira_status_config WHERE site = $1 AND state IN ('APPROVED','PROPOSED')
		ORDER BY project_id, (state = 'APPROVED') DESC, version DESC`, site)
	if err != nil {
		return nil, nil, nil, err
	}
	approvedAt := map[string]time.Time{}
	for rows.Next() {
		var pid, state string
		var version int
		var pausing, terminal, exStatus, exRes []string
		var at *time.Time
		if err := rows.Scan(&pid, &version, &state, &pausing, &terminal, &exStatus, &exRes, &at); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		v := version
		pc := projectConfig{version: &v, cfg: StatusConfig{Version: version, Approved: state == "APPROVED", Pausing: toSet(pausing),
			Terminal: toSet(terminal), ExcludedStatus: toSet(exStatus), ExcludedResolution: toSet(exRes), Known: map[string]bool{}}}
		for _, list := range [][]string{pausing, terminal, exStatus} {
			for _, id := range list {
				pc.cfg.Known[id] = true
			}
		}
		if at != nil {
			approvedAt[pid] = *at
		}
		out[pid] = pc
	}
	rows.Close()
	// Resolutions that existed at approval time are classified (excluded or not) by that approval.
	rrows, err := b.tx.Query(ctx, `SELECT resolution_id, first_seen_at FROM jira_resolution WHERE site = $1`, site)
	if err != nil {
		return nil, nil, nil, err
	}
	type seenRes struct {
		id string
		at time.Time
	}
	var resolutions []seenRes
	for rrows.Next() {
		var r seenRes
		if err := rrows.Scan(&r.id, &r.at); err != nil {
			rrows.Close()
			return nil, nil, nil, err
		}
		resolutions = append(resolutions, r)
	}
	rrows.Close()
	for pid, pc := range out {
		at, approved := approvedAt[pid]
		if !approved {
			continue
		}
		pc.cfg.KnownResolutions = map[string]bool{}
		for id := range pc.cfg.ExcludedResolution {
			pc.cfg.KnownResolutions[id] = true
		}
		for _, r := range resolutions {
			if !r.at.After(at) {
				pc.cfg.KnownResolutions[r.id] = true
			}
		}
		out[pid] = pc
	}
	// A status counts as classified when the operator could see it at approval time.
	krows, err := b.tx.Query(ctx, `SELECT project_id, status_id, first_seen_at FROM jira_project_status WHERE site = $1`, site)
	if err != nil {
		return nil, nil, nil, err
	}
	for krows.Next() {
		var pid, sid string
		var seen time.Time
		if err := krows.Scan(&pid, &sid, &seen); err != nil {
			krows.Close()
			return nil, nil, nil, err
		}
		if pc, ok := out[pid]; ok {
			if at, approved := approvedAt[pid]; approved && !seen.After(at) {
				pc.cfg.Known[sid] = true
			}
		}
	}
	krows.Close()
	return out, doneStatus, names, nil
}

// buildBugs derives one fact per bug (stable issue id): state, eligibility, development-side running time
// and elapsed time as of the cutoff, reopen count and QA detection. Nothing is attributed to a person.
func (b *builder) buildBugs(ctx context.Context) error {
	srows, err := b.tx.Query(ctx, `SELECT DISTINCT site FROM jira_issue ORDER BY 1`)
	if err != nil {
		return err
	}
	sites, err := pgx.CollectRows(srows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	labelsWanted := map[string]bool{}
	for _, l := range b.cfg.Jira.QADetectionLabels {
		if !b.cfg.Metrics.QALabelCaseSensitive {
			l = strings.ToLower(l)
		}
		labelsWanted[l] = true
	}
	for _, site := range sites {
		configs, doneStatus, statusNames, err := b.loadStatusConfigs(ctx, site)
		if err != nil {
			return err
		}
		type change struct {
			id       string
			seq      int
			at       time.Time
			field    string
			from, to string
			fromS    string
			toS      string
		}
		changes := map[string][]change{}
		crows, err := b.tx.Query(ctx, `SELECT issue_id, changelog_id, item_seq, at, field, from_value, to_value, from_string, to_string
			FROM jira_change WHERE site = $1 AND field IN ('status','resolution','labels','module')`, site)
		if err != nil {
			return err
		}
		for crows.Next() {
			var issue string
			var c change
			if err := crows.Scan(&issue, &c.id, &c.seq, &c.at, &c.field, &c.from, &c.to, &c.fromS, &c.toS); err != nil {
				crows.Close()
				return err
			}
			changes[issue] = append(changes[issue], c)
		}
		crows.Close()
		if err := crows.Err(); err != nil {
			return err
		}
		rows, err := b.tx.Query(ctx, `SELECT issue_id, key, project_id, status_id, resolution_id, created_at, labels, module_ids, priority_name, history_status
			FROM jira_issue WHERE site = $1 AND is_bug AND in_scope AND created_at < $2 ORDER BY issue_id`, site, b.cutoff)
		if err != nil {
			return err
		}
		var out [][]any
		for rows.Next() {
			var id, key, project, status, resolution, priority, history string
			var created time.Time
			var labels, modules []string
			if err := rows.Scan(&id, &key, &project, &status, &resolution, &created, &labels, &modules, &priority, &history); err != nil {
				rows.Close()
				return err
			}
			pc, ok := configs[project]
			if !ok {
				pc = projectConfig{cfg: StatusConfig{Approved: false, Terminal: doneStatus, Pausing: doneStatus, Known: map[string]bool{}}}
			}
			in := BugInput{Created: created, CurrentStatus: status, HistoryComplete: history == "COMPLETE"}
			var resChanges []FieldChange
			var labelChanges, moduleChanges []SetChange
			for _, c := range changes[id] {
				switch c.field {
				case "status":
					in.Changes = append(in.Changes, StatusChange{At: c.at, ChangelogID: c.id, Seq: c.seq, From: c.from, To: c.to})
				case "resolution":
					resChanges = append(resChanges, FieldChange{At: c.at, ChangelogID: c.id, Seq: c.seq, From: c.from, To: c.to})
				case "labels":
					labelChanges = append(labelChanges, SetChange{At: c.at, ChangelogID: c.id, Seq: c.seq, From: strings.Fields(c.fromS), To: strings.Fields(c.toS)})
				case "module":
					moduleChanges = append(moduleChanges, SetChange{At: c.at, ChangelogID: c.id, Seq: c.seq, From: parseIDSet(c.from), To: parseIDSet(c.to)})
				}
			}
			in.ResolutionID = ValueAsOf(resolution, resChanges, b.cutoff)
			res, err := ComputeBug(in, pc.cfg, b.cutoff)
			if err != nil {
				continue // created after the cutoff
			}
			var running, elapsed *int64
			var reopen *int
			e := int64(res.Elapsed / time.Second)
			elapsed = &e
			if res.Complete {
				r := int64(res.Running / time.Second)
				running = &r
			}
			if in.HistoryComplete {
				n := res.ReopenCount
				reopen = &n
			}
			var qa *bool
			if labels != nil {
				found := false
				for _, l := range SetAsOf(labels, labelChanges, b.cutoff) {
					if !b.cfg.Metrics.QALabelCaseSensitive {
						l = strings.ToLower(l)
					}
					if labelsWanted[l] {
						found = true
					}
				}
				qa = &found
			}
			var mods any
			if modules != nil {
				m := SetAsOf(modules, moduleChanges, b.cutoff)
				if m == nil {
					m = []string{}
				}
				mods = m
			}
			out = append(out, []any{b.runID, site, id, key, project, created, res.State, res.ResolvedAt, res.Eligible, res.Exclusion,
				map[bool]string{true: "COMPLETE", false: "INCOMPLETE"}[res.Complete], res.IncompleteReason, running, elapsed, reopen, qa,
				mods, priority, res.StatusAtCutoff, statusNames[res.StatusAtCutoff], pc.version})
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := b.tx.CopyFrom(ctx, pgx.Identifier{"m_bug"}, []string{"run_id", "site", "issue_id", "key", "project_id", "created_at", "state",
			"resolved_at", "eligible", "exclusion", "duration_status", "incomplete_reason", "running_seconds", "elapsed_seconds", "reopen_count",
			"qa_detected", "module_ids", "priority_name", "status_id", "status_name", "config_version"}, pgx.CopyFromRows(out)); err != nil {
			return err
		}
	}
	return nil
}

// buildTests derives the QA inventory as of the cutoff from dated observations. History starts at the
// first observation: a cutoff before it yields no inventory (unavailable, not zero).
func (b *builder) buildTests(ctx context.Context) error {
	inactive := toSet(b.cfg.QA.InactiveStatusIDs)
	rows, err := b.tx.Query(ctx, `
		SELECT DISTINCT ON (o.site, o.issue_id) o.site, o.issue_id, t.key, o.status_id, o.module_ids, o.automation_option_id, o.in_scope, o.observed_at
		FROM qa_test_case_obs o JOIN qa_test_case t ON t.site = o.site AND t.issue_id = o.issue_id
		WHERE o.observed_at <= $1 ORDER BY o.site, o.issue_id, o.observed_at DESC`, b.cutoff)
	if err != nil {
		return err
	}
	var out [][]any
	for rows.Next() {
		var site, id, key, status, option string
		var modules []string
		var inScope bool
		var at time.Time
		if err := rows.Scan(&site, &id, &key, &status, &modules, &option, &inScope, &at); err != nil {
			rows.Close()
			return err
		}
		var mods any
		if modules != nil {
			mods = modules
		}
		out = append(out, []any{b.runID, site, id, key, mods, inScope && !inactive[status],
			ClassifyAutomation(option, b.cfg.QA.AutomationMap), at})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	_, err = b.tx.CopyFrom(ctx, pgx.Identifier{"m_test_case"}, []string{"run_id", "site", "issue_id", "key", "module_ids", "active", "class",
		"observed_at"}, pgx.CopyFromRows(out))
	return err
}

// buildQualityFeeds freezes repository analyses and lifecycle findings known at the cutoff.
func (b *builder) buildQualityFeeds(ctx context.Context) error {
	if _, err := b.tx.Exec(ctx, `
		INSERT INTO m_analysis (run_id, repo_id, source, project_key, branch, analysis_id, analysed_at, coverage_pct, tests, pass_pct,
		                        lines_to_cover, uncovered_lines, test_failures, test_errors)
		SELECT $1, m.repo_id, a.source, a.project_key, a.branch, a.analysis_id, a.analysed_at, a.coverage_pct::float8, a.tests,
		       a.test_success_pct::float8, a.lines_to_cover, a.uncovered_lines, a.test_failures, a.test_errors
		FROM sonar_analysis a
		JOIN sonar_project_map m ON m.source = a.source AND m.project_key = a.project_key AND m.branch = a.branch
		     AND m.effective_from <= a.analysed_at AND (m.effective_to IS NULL OR m.effective_to > a.analysed_at)
		WHERE a.analysed_at <= $2`, b.runID, b.cutoff); err != nil {
		return err
	}
	_, err := b.tx.Exec(ctx, `
		INSERT INTO m_finding (run_id, source, finding_id, repo_id, category, severity, status, detected_at, fixed_at)
		SELECT $1, source, finding_id, repo_id, category, severity, status, detected_at, fixed_at
		FROM security_finding WHERE first_observed_at <= $2`, b.runID, b.cutoff)
	return err
}

// buildScans compares, for every qualifying completed PR, the scan of its final revision with a scan of
// its exact target commit. Read-only evidence: no branch finding is opened or closed here.
func (b *builder) buildScans(ctx context.Context) error {
	scansByRepo := map[int64][]*Scan{}
	byID := map[int64]*Scan{}
	hashToSHA := map[int64]map[string]string{} // repo → artifact hash → scanned sha
	type pending struct {
		scan *Scan
		repo int64
		hash string
	}
	var withBaseline []pending
	rows, err := b.tx.Query(ctx, `SELECT id, repo_id, build_id, COALESCE(pr_number,0), scanned_sha, parent_shas, scan_complete, evidence_status,
		config_sig, finished_at, artifact_hash, baseline_artifact_hash FROM ci_scan WHERE finished_at IS NULL OR finished_at <= $1 ORDER BY id`, b.cutoff)
	if err != nil {
		return err
	}
	for rows.Next() {
		s := &Scan{}
		var repo int64
		var evidence, hash, baseHash string
		var finished *time.Time
		if err := rows.Scan(&s.ID, &repo, &s.BuildID, &s.PRNumber, &s.ScannedSHA, &s.ParentSHAs, &s.Complete, &evidence, &s.ConfigSig,
			&finished, &hash, &baseHash); err != nil {
			rows.Close()
			return err
		}
		s.EvidenceOK = evidence == "OK"
		if finished != nil {
			s.FinishedAt = *finished
		}
		scansByRepo[repo] = append(scansByRepo[repo], s)
		byID[s.ID] = s
		if hash != "" {
			if hashToSHA[repo] == nil {
				hashToSHA[repo] = map[string]string{}
			}
			hashToSHA[repo][hash] = s.ScannedSHA
		}
		if baseHash != "" {
			withBaseline = append(withBaseline, pending{s, repo, baseHash})
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Native baseline provenance: the baseline file is traceable when it is byte-identical to the stored
	// result artifact of another scan in the same repository.
	for _, p := range withBaseline {
		p.scan.BaselineSHA = hashToSHA[p.repo][p.hash]
	}
	frows, err := b.tx.Query(ctx, `SELECT ci_scan_id, fingerprint, ordinal, severity, native_new FROM ci_scan_finding ORDER BY ci_scan_id, fingerprint, ordinal`)
	if err != nil {
		return err
	}
	for frows.Next() {
		var id int64
		var f ScanFinding
		if err := frows.Scan(&id, &f.Fingerprint, &f.Ordinal, &f.Severity, &f.NativeNew); err != nil {
			frows.Close()
			return err
		}
		if s := byID[id]; s != nil {
			s.Findings = append(s.Findings, f)
		}
	}
	frows.Close()
	if err := frows.Err(); err != nil {
		return err
	}
	prows, err := b.tx.Query(ctx, `
		SELECT m.pull_request_id, m.repo_id, m.pr_number, m.closed_at, p.last_merge_source_sha, p.last_merge_target_sha,
		       COALESCE((SELECT i.common_sha = i.target_sha AND i.common_sha <> '' FROM pr_iteration i
		                 WHERE i.pull_request_id = p.id ORDER BY i.iteration_id DESC LIMIT 1), false)
		FROM m_pr m JOIN pull_request p ON p.id = m.pull_request_id
		WHERE m.run_id = $1 AND m.qualifying ORDER BY m.pull_request_id`, b.runID)
	if err != nil {
		return err
	}
	var out [][]any
	for prows.Next() {
		var prID, repo int64
		var pr PRForScan
		var closed *time.Time
		if err := prows.Scan(&prID, &repo, &pr.Number, &closed, &pr.FinalSourceSHA, &pr.TargetSHA, &pr.TargetIsAncestr); err != nil {
			prows.Close()
			return err
		}
		if closed != nil {
			pr.ClosedAt = *closed
		}
		cmp := ComparePRScan(pr, scansByRepo[repo])
		status := "NA"
		var total *int
		by := map[string]int{}
		var prScan, baseScan *int64
		prSHA := ""
		if cmp.PRScan != nil {
			id := cmp.PRScan.ID
			prScan, prSHA = &id, cmp.PRScan.ScannedSHA
		}
		if cmp.Baseline != nil {
			id := cmp.Baseline.ID
			baseScan = &id
		}
		subset := ""
		if cmp.Compared {
			status = "COMPARED"
			n := cmp.NewTotal
			total = &n
			for sev, c := range cmp.NewBySeverity {
				by[severityLabel(sev)] = c
			}
			subset = "all findings"
			if cmp.Method == "native_baseline" {
				subset = "baseline-and-policy filtered (native)"
			}
		}
		bj, err := json.Marshal(by)
		if err != nil {
			prows.Close()
			return err
		}
		out = append(out, []any{b.runID, prID, status, cmp.Reason, cmp.Method, subset, prScan, baseScan, prSHA, cmp.BaselineSHA, total, bj})
	}
	prows.Close()
	if err := prows.Err(); err != nil {
		return err
	}
	_, err = b.tx.CopyFrom(ctx, pgx.Identifier{"m_pr_scan"}, []string{"run_id", "pull_request_id", "status", "reason", "method", "subset",
		"pr_scan_id", "baseline_scan_id", "pr_scan_sha", "baseline_sha", "new_total", "new_by_severity"}, pgx.CopyFromRows(out))
	return err
}

// severityLabel maps Veracode's 0–5 scale to names.
func severityLabel(sev int) string {
	switch sev {
	case 5:
		return "very_high"
	case 4:
		return "high"
	case 3:
		return "medium"
	case 2:
		return "low"
	case 1:
		return "very_low"
	}
	return "informational"
}

// buildContext freezes repositories, branch rules, teams, projects, coverage and policies with the run.
func (b *builder) buildContext(ctx context.Context) error {
	doc := &b.ctxDoc
	doc.Site = b.cfg.Jira.SiteURL
	doc.Notes = b.notes
	doc.Modules = map[string]string{}
	doc.Policy = PolicyInfo{MetricsVersion: Version, CommitLOCVersion: b.cfg.Metrics.CommitLOC.Version, BotsVersion: b.cfg.Metrics.Bots.Version,
		OversizeThreshold: b.cfg.Metrics.CommitLOC.OversizeThreshold, ApprovalMinVote: b.approval, IncludeRoot: b.cfg.Organisation.IncludeRoot,
		QALabels: b.cfg.Jira.QADetectionLabels, AutomationFieldID: b.cfg.QA.AutomationFieldID}

	repos, err := b.repos(ctx)
	if err != nil {
		return err
	}
	for _, r := range repos {
		info := RepoInfo{ID: r.ID, ADOID: r.ADOID, Name: r.Name, Status: r.Status, Detail: r.Detail, WebURL: r.WebURL}
		if r.DefaultRef != nil {
			info.DefaultRef = *r.DefaultRef
		}
		crows, err := b.tx.Query(ctx, `SELECT ref, NULLIF(effective_from, '-infinity'), effective_to, origin FROM contribution_branch
			WHERE repo_id = $1 ORDER BY effective_from, id`, r.ID)
		if err != nil {
			return err
		}
		for crows.Next() {
			var c ContribInfo
			if err := crows.Scan(&c.Ref, &c.From, &c.To, &c.Origin); err != nil {
				crows.Close()
				return err
			}
			info.Contribution = append(info.Contribution, c)
		}
		crows.Close()
		var inf InferenceInfo
		var ref *string
		var dist []byte
		err = b.tx.QueryRow(ctx, `SELECT status, inferred_ref, sample, distribution, note, applied FROM branch_inference
			WHERE repo_id = $1 ORDER BY at DESC, id DESC LIMIT 1`, r.ID).Scan(&inf.Status, &ref, &inf.Sample, &dist, &inf.Note, &inf.Applied)
		if err == nil {
			if ref != nil {
				inf.Ref = *ref
			}
			_ = json.Unmarshal(dist, &inf.Distribution)
			info.Inference = &inf
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		doc.Repos = append(doc.Repos, info)
	}

	trows, err := b.tx.Query(ctx, `SELECT t.id, t.key, t.name, t.lead_object_id, t.provenance FROM team t ORDER BY t.key`)
	if err != nil {
		return err
	}
	type teamRow struct {
		id   int64
		info TeamInfo
		lead *string
	}
	var teams []teamRow
	for trows.Next() {
		var t teamRow
		if err := trows.Scan(&t.id, &t.info.Key, &t.info.Name, &t.lead, &t.info.LeadNote); err != nil {
			trows.Close()
			return err
		}
		teams = append(teams, t)
	}
	trows.Close()
	for _, t := range teams {
		if t.lead != nil {
			if pid, ok := b.byObject[*t.lead]; ok {
				p := pid
				t.info.LeadPersonID = &p
			} else {
				t.info.LeadNote = "lead is not part of the organisation snapshot of this run"
			}
		}
		srows, err := b.tx.Query(ctx, `SELECT kind, external_id, NULLIF(effective_from, '-infinity'), effective_to FROM team_scope
			WHERE team_id = $1 ORDER BY kind, external_id, effective_from`, t.id)
		if err != nil {
			return err
		}
		for srows.Next() {
			var kind string
			var s ScopeRef
			if err := srows.Scan(&kind, &s.ID, &s.From, &s.To); err != nil {
				srows.Close()
				return err
			}
			switch kind {
			case "jira_module":
				t.info.JiraModules = append(t.info.JiraModules, s)
			case "qa_module":
				t.info.QAModules = append(t.info.QAModules, s)
			case "jira_project":
				t.info.JiraProjects = append(t.info.JiraProjects, s)
			}
		}
		srows.Close()
		doc.Teams = append(doc.Teams, t.info)
	}

	prows, err := b.tx.Query(ctx, `
		SELECT p.project_id, p.key, p.name, p.status,
		       COALESCE((SELECT c.state FROM jira_status_config c WHERE c.site = p.site AND c.project_id = p.project_id AND c.state IN ('APPROVED','PROPOSED')
		                 ORDER BY (c.state = 'APPROVED') DESC, c.version DESC LIMIT 1), 'NONE'),
		       COALESCE((SELECT c.version FROM jira_status_config c WHERE c.site = p.site AND c.project_id = p.project_id AND c.state IN ('APPROVED','PROPOSED')
		                 ORDER BY (c.state = 'APPROVED') DESC, c.version DESC LIMIT 1), 0)
		FROM jira_project p ORDER BY p.key`)
	if err != nil {
		return err
	}
	for prows.Next() {
		var p ProjectInfo
		if err := prows.Scan(&p.ID, &p.Key, &p.Name, &p.Status, &p.ConfigState, &p.ConfigVersion); err != nil {
			prows.Close()
			return err
		}
		doc.Projects = append(doc.Projects, p)
	}
	prows.Close()

	orows, err := b.tx.Query(ctx, `SELECT option_id, value FROM jira_option WHERE field_id = ANY($1)`, b.cfg.Jira.ModuleFieldIDs)
	if err != nil {
		return err
	}
	for orows.Next() {
		var id, v string
		if err := orows.Scan(&id, &v); err != nil {
			orows.Close()
			return err
		}
		doc.Modules[id] = v
	}
	orows.Close()

	cvrows, err := b.tx.Query(ctx, `SELECT source, scope_key, stream, label, status, detail, data_through, last_success_at, last_attempt_at, sample_size, gaps
		FROM coverage ORDER BY source, stream, label, scope_key`)
	if err != nil {
		return err
	}
	for cvrows.Next() {
		var c CoverageRow
		if err := cvrows.Scan(&c.Source, &c.Scope, &c.Stream, &c.Label, &c.Status, &c.Detail, &c.DataThrough, &c.LastSuccess, &c.LastAttempt,
			&c.Sample, &c.Gaps); err != nil {
			cvrows.Close()
			return err
		}
		doc.Coverage = append(doc.Coverage, c)
	}
	cvrows.Close()

	frows, err := b.tx.Query(ctx, `SELECT DISTINCT ON (source, scope_key) source, scope_key, categories, observed_at, complete
		FROM security_feed WHERE observed_at <= $1 ORDER BY source, scope_key, observed_at DESC`, b.cutoff)
	if err != nil {
		return err
	}
	for frows.Next() {
		var f FeedInfo
		if err := frows.Scan(&f.Source, &f.Scope, &f.Categories, &f.ObservedAt, &f.Complete); err != nil {
			frows.Close()
			return err
		}
		doc.Feeds = append(doc.Feeds, f)
	}
	frows.Close()
	return frows.Err()
}
