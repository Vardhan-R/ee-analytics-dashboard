package collect

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/ado"
	"ee-analytics/internal/gitx"
	"ee-analytics/internal/httpx"
	"ee-analytics/internal/metrics"
	"ee-analytics/internal/orchestrator"
	"ee-analytics/internal/storage"
	"ee-analytics/internal/veracode"
)

// ---------------------------------------------------------------- git: commits and line statistics

// cleanRemote drops the "org@" user part Azure DevOps puts into clone URLs; credentials are supplied per
// process through the environment, never through the URL.
func cleanRemote(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	u.User = nil
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

func gitIdentity(name, email string) storage.Identity {
	ext := strings.ToLower(strings.TrimSpace(email))
	if ext == "" {
		ext = "noemail:" + strings.ToLower(strings.TrimSpace(name))
	}
	return storage.Identity{Source: "git", Scope: "", ExternalID: ext, DisplayName: name, UniqueName: strings.TrimSpace(email)}
}

func toFileStats(files []gitx.FileStat) []storage.FileStat {
	out := make([]storage.FileStat, 0, len(files))
	for _, f := range files {
		out = append(out, storage.FileStat{Path: f.Path, OldPath: f.OldPath, ChangeType: f.ChangeType, Added: f.Added, Removed: f.Removed, Binary: f.Binary})
	}
	return out
}

// handleGit maintains the persistent bare clone of one repository and derives from it:
//   - every commit reachable from the integration branch (contribution branch, else default ref; parents, author/committer identity and time),
//     with reachability reconciled after force-pushes or a default-branch change;
//   - per-file line statistics of each commit against its first parent (empty tree for root commits);
//   - the integrated before/after diff of every completed PR (merge, squash and rebase strategies).
//
// Nothing from the repository is executed and no work tree is created. Missing commits are recorded as
// UNAVAILABLE and ambiguous integration evidence as AMBIGUOUS — never as zero lines.
func (d *Deps) handleGit(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p repoParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	at := d.now()
	if d.Git == nil {
		if err := storage.SaveGitState(ctx, d.Store.Pool, p.RepoID, "DISABLED", "git fallback disabled (git.enabled=false)", "", "", at); err != nil {
			return err
		}
		return uc.Complete(ctx, progress{Note: "git disabled"}, nil)
	}
	repo, err := storage.GetRepo(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	if repo.DefaultRef == "" {
		_ = storage.SaveGitState(ctx, d.Store.Pool, p.RepoID, "EMPTY", "no default ref", "", "", at)
		return uc.Complete(ctx, progress{Note: "empty repository"}, nil)
	}
	// Commits are enumerated on the integration branch (contribution branch), not the default ref.
	intRef, err := storage.IntegrationRef(ctx, d.Store.Pool, p.RepoID, repo.DefaultRef)
	if err != nil {
		return err
	}
	release, err := d.gitSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	r, err := d.Git.Open(repo.ADORepoID)
	if err != nil {
		return orchestrator.Permanent(err)
	}
	if err := r.EnsureCloned(ctx, cleanRemote(repo.RemoteURL)); err != nil {
		_ = storage.SaveGitState(ctx, d.Store.Pool, p.RepoID, "FAILED", err.Error(), "", "", at)
		return fmt.Errorf("prepare clone of %s: %w", repo.Name, err)
	}
	// Downloads of earlier fetches that did not finish are never reused (git cannot resume a fetch): free the space.
	// A fetch still writing its file (another process using the same clone directory) keeps it fresh.
	if files, bytes, err := r.CleanStaleTemp(ctx, 30*time.Minute); err != nil {
		uc.Log.Warn("could not remove stale temporary packs", "repo", repo.Name, "err", err)
	} else if files > 0 {
		uc.Log.Info("removed stale temporary packs", "repo", repo.Name, "files", files, "mib", bytes>>20)
	}
	if err := r.Fetch(ctx); err != nil {
		_ = storage.SaveGitState(ctx, d.Store.Pool, p.RepoID, "FAILED", err.Error(), "", "", at)
		return fmt.Errorf("fetch %s: %w", repo.Name, err)
	}
	tip, ok, err := r.ResolveRef(ctx, intRef)
	if err != nil {
		return err
	}
	if !ok {
		_ = storage.SaveGitState(ctx, d.Store.Pool, p.RepoID, "EMPTY", "default ref "+intRef+" not present on the remote", "", "", at)
		return uc.Complete(ctx, progress{Note: "default ref missing"}, nil)
	}
	state, err := storage.GetGitState(ctx, d.Store.Pool, p.RepoID)
	if err != nil {
		return err
	}
	var exclude []string
	full := true
	if state.DefaultRef == intRef && state.DefaultTipSHA != "" {
		if has, _ := r.HasCommit(ctx, state.DefaultTipSHA); has {
			if anc, aerr := r.IsAncestor(ctx, state.DefaultTipSHA, tip); aerr == nil && anc {
				exclude, full = []string{state.DefaultTipSHA}, false // fast-forward: only new commits
			}
		}
	}
	cache := storage.NewIdentityCache(d.Store.Pool, at)
	var total int64
	var reachable []string
	if full || state.DefaultTipSHA != tip {
		err = r.Log(ctx, tip, exclude, func(batch []gitx.Commit) error {
			rows := make([]storage.GitCommit, 0, len(batch))
			for _, c := range batch {
				id, err := cache.ID(ctx, gitIdentity(c.AuthorName, c.AuthorEmail))
				if err != nil {
					return err
				}
				rows = append(rows, storage.GitCommit{SHA: c.SHA, TreeSHA: c.Tree, Parents: c.Parents, AuthorName: c.AuthorName,
					AuthorEmail: c.AuthorEmail, AuthorAt: c.AuthorTime, CommitterName: c.CommitterName, CommitterEmail: c.CommitterEmail,
					CommitterAt: c.CommitterTime, AuthorIdentityID: id})
				if full {
					reachable = append(reachable, c.SHA)
				}
			}
			total += int64(len(rows))
			return uc.Checkpoint(ctx, progress{Items: total, Note: "commits"}, func(tx pgx.Tx) error {
				return storage.SaveCommits(ctx, tx, p.RepoID, intRef, rows, at)
			})
		})
		if err != nil {
			return fmt.Errorf("enumerate commits of %s: %w", repo.Name, err)
		}
		if full {
			// History was rewritten or the default ref changed: drop memberships that are no longer reachable.
			if err := uc.Checkpoint(ctx, progress{Items: total, Note: "reconcile reachability"}, func(tx pgx.Tx) error {
				_, err := storage.ReconcileRefMembership(ctx, tx, p.RepoID, intRef, reachable, at)
				return err
			}); err != nil {
				return err
			}
		}
	}

	// Line statistics per commit (first parent, or the empty tree for a root commit).
	after := ""
	for {
		todo, err := storage.CommitsWithoutStat(ctx, d.Store.Pool, p.RepoID, intRef, after, gitx.DiffConfigVersion, 200)
		if err != nil {
			return err
		}
		if len(todo) == 0 {
			break
		}
		stats := make([]storage.CommitStat, 0, len(todo))
		for _, c := range todo {
			after = c.SHA
			st := storage.CommitStat{SHA: c.SHA, DiffConfig: gitx.DiffConfigVersion, DiffBase: "empty-tree", DiffBaseSHA: gitx.EmptyTreeSHA}
			base := ""
			if len(c.Parents) > 0 {
				base, st.DiffBase, st.DiffBaseSHA = c.Parents[0], "first-parent", c.Parents[0]
			}
			ds, derr := r.DiffTrees(ctx, base, c.SHA)
			switch {
			case derr == nil:
				a, rm := ds.Added, ds.Removed
				st.Status, st.Added, st.Removed, st.Files = "MEASURED", &a, &rm, toFileStats(ds.Files)
			case errors.Is(derr, gitx.ErrCommitUnavailable):
				st.Status, st.Reason = "UNAVAILABLE", "commit or parent not present in the clone"
			case ctx.Err() != nil:
				return ctx.Err()
			default:
				st.Status, st.Reason = "ERROR", derr.Error()
			}
			stats = append(stats, st)
		}
		total += int64(len(stats))
		if err := uc.Checkpoint(ctx, progress{Items: total, Note: "commit line statistics"}, func(tx pgx.Tx) error {
			return storage.SaveCommitStats(ctx, tx, p.RepoID, stats, d.now())
		}); err != nil {
			return err
		}
	}

	// Integrated diff of completed PRs (all targets, so a later branch-rule change needs no recollection).
	var afterID int64
	for {
		prs, err := storage.PRsWithoutLOC(ctx, d.Store.Pool, p.RepoID, afterID, gitx.DiffConfigVersion, 100)
		if err != nil {
			return err
		}
		if len(prs) == 0 {
			break
		}
		locs := make([]storage.PRLOC, 0, len(prs))
		for _, pr := range prs {
			afterID = pr.ID
			loc, err := d.measurePR(ctx, r, pr)
			if err != nil {
				return err
			}
			locs = append(locs, loc)
		}
		total += int64(len(locs))
		if err := uc.Checkpoint(ctx, progress{Items: total, Note: "pull request line statistics"}, func(tx pgx.Tx) error {
			for _, l := range locs {
				if err := storage.SavePRLOC(ctx, tx, l, d.now()); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return uc.Complete(ctx, progress{Items: total}, func(tx pgx.Tx) error {
		return storage.SaveGitState(ctx, tx, p.RepoID, "OK", "", intRef, tip, d.now())
	})
}

// measurePR determines the integrated before/after trees of a completed PR and measures them.
func (d *Deps) measurePR(ctx context.Context, r *gitx.Repo, pr storage.PRToMeasure) (storage.PRLOC, error) {
	loc := storage.PRLOC{PRID: pr.ID, DiffConfig: gitx.DiffConfigVersion}
	plan, reason, ok := metrics.PlanPRDiff(pr.Strategy, pr.TargetSHA, pr.MergeSHA)
	if !ok {
		loc.Status, loc.Reason = "AMBIGUOUS", reason
		return loc, nil
	}
	loc.BaseSHA, loc.HeadSHA, loc.Method = plan.Base, plan.Head, plan.Method
	head, err := r.GetCommit(ctx, plan.Head)
	if err != nil {
		if errors.Is(err, gitx.ErrCommitUnavailable) {
			loc.Status, loc.Reason = "UNAVAILABLE", "merge commit not present in the clone (target branch deleted or history rewritten)"
			return loc, nil
		}
		if errors.Is(err, gitx.ErrInvalidArgument) {
			loc.Status, loc.Reason = "AMBIGUOUS", "recorded merge commit id is not a valid object id"
			return loc, nil
		}
		return loc, err
	}
	switch plan.Check {
	case "first-parent":
		if len(head.Parents) == 0 || head.Parents[0] != plan.Base {
			// The recorded target commit is not what the merge was built on (e.g. the target moved between the
			// last merge attempt and completion). Use the actual first parent only for a true merge/squash commit.
			if len(head.Parents) == 0 {
				loc.Status, loc.Reason = "AMBIGUOUS", "merge commit has no parent"
				return loc, nil
			}
			if pr.Strategy != "squash" && len(head.Parents) < 2 {
				// A merge strategy was recorded but the commit is not a merge: its single parent is not known to be
				// the integration base, so measuring against it could count only the last commit of the PR.
				loc.Status, loc.Reason = "AMBIGUOUS", "recorded target commit is not the parent of the recorded merge commit, which is not a merge"
				return loc, nil
			}
			loc.BaseSHA = head.Parents[0]
			loc.Method += "+actual-first-parent"
		}
		if pr.Strategy == "squash" && len(head.Parents) != 1 {
			loc.Status, loc.Reason = "AMBIGUOUS", "squash strategy recorded but the commit is a merge"
			return loc, nil
		}
	case "ancestor":
		anc, err := r.IsAncestor(ctx, plan.Base, plan.Head)
		if err != nil {
			if errors.Is(err, gitx.ErrCommitUnavailable) {
				loc.Status, loc.Reason = "UNAVAILABLE", "target commit not present in the clone"
				return loc, nil
			}
			return loc, err
		}
		if !anc {
			loc.Status, loc.Reason = "AMBIGUOUS", "recorded target commit is not an ancestor of the rebased head"
			return loc, nil
		}
	}
	ds, err := r.DiffTrees(ctx, loc.BaseSHA, loc.HeadSHA)
	switch {
	case err == nil:
		a, rm := ds.Added, ds.Removed
		loc.Status, loc.Added, loc.Removed, loc.Files = "MEASURED", &a, &rm, toFileStats(ds.Files)
	case errors.Is(err, gitx.ErrCommitUnavailable):
		loc.Status, loc.Reason = "UNAVAILABLE", "base commit not present in the clone"
	case ctx.Err() != nil:
		return loc, ctx.Err()
	default:
		loc.Status, loc.Reason = "ERROR", err.Error()
	}
	return loc, nil
}

// ---------------------------------------------------------------- CI scan evidence (Veracode Pipeline Scan)

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// handleCIScans reads existing Azure Pipelines runs that executed Veracode Pipeline Scan and stores the
// published results as evidence. It never queues, cancels or reconfigures a pipeline. Completion is
// read from the scan result itself; the build result (policy gate) is stored separately.
func (d *Deps) handleCIScans(ctx context.Context, uc *orchestrator.UnitContext) error {
	var p repoParams
	if err := uc.Params(&p); err != nil {
		return orchestrator.Permanent(err)
	}
	vc := d.Cfg.Security.VeracodeCI
	if !vc.Enabled {
		// Switched off after the unit was planned (for example before resuming a run): no request is made, and the
		// scope is reported as unavailable rather than as "no scans", so PR comparisons stay N/A with a reason.
		at := d.now()
		return uc.Complete(ctx, progress{}, func(tx pgx.Tx) error {
			return storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcADO, ScopeKey: repoScope(p.ADORepoID), Stream: StreamScans,
				Label: p.Name, Status: "UNAVAILABLE", Detail: "Veracode CI evidence collection disabled (security.veracode_ci.enabled=false)",
				At: at, RunID: uc.Run.ID})
		})
	}
	pattern, err := regexp.Compile(vc.DefinitionPattern)
	if err != nil {
		return orchestrator.Permanent(err)
	}
	since := uc.Run.Cutoff.AddDate(0, 0, -vc.LookbackDays)
	if p.From != nil {
		since = *p.From
	}
	q := ado.BuildQuery{RepositoryID: p.ADORepoID, StatusFilter: "completed", MinTime: &since}
	if p.To != nil {
		q.MaxTime = p.To
	}
	var builds []ado.Build
	err = d.ADO.ListBuilds(ctx, q, func(page []ado.Build) error {
		for _, b := range page {
			if pattern.MatchString(b.DefinitionName) && (b.FinishTime == nil || b.FinishTime.Before(uc.Run.Cutoff)) {
				builds = append(builds, b)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("list builds of %s: %w", p.Name, err)
	}
	var stored, withEvidence int64
	for _, b := range builds {
		have, err := storage.HasCIScanEvidence(ctx, d.Store.Pool, veracode.Source, p.RepoID, b.ID)
		if err != nil {
			return err
		}
		if have {
			withEvidence++
			continue
		}
		scan, err := d.readScan(ctx, p, b)
		if err != nil {
			return fmt.Errorf("scan evidence of build %d: %w", b.ID, err)
		}
		at := d.now()
		if err := d.Store.Tx(ctx, func(tx pgx.Tx) error { return storage.SaveCIScan(ctx, tx, scan, at) }); err != nil {
			return err
		}
		stored++
		if scan.EvidenceStatus == "OK" {
			withEvidence++
		}
		if stored%10 == 0 {
			_ = uc.Checkpoint(ctx, progress{Items: stored}, nil)
		}
	}
	at := d.now()
	n := int64(len(builds))
	return uc.Complete(ctx, progress{Items: stored}, func(tx pgx.Tx) error {
		status, detail := "OK", fmt.Sprintf("%d scan runs in the last %d days, %d with usable results", n, vc.LookbackDays, withEvidence)
		if n == 0 {
			status, detail = "EMPTY", fmt.Sprintf("no pipeline run matching %q in the last %d days (pull-request runs are retained ~30 days)", vc.DefinitionPattern, vc.LookbackDays)
		}
		return storage.PutCoverage(ctx, tx, storage.Coverage{Source: SrcADO, ScopeKey: repoScope(p.ADORepoID), Stream: StreamScans, Label: p.Name,
			Status: status, Detail: detail, DataThrough: &at, Success: true, At: at, SampleSize: &n, Gaps: n - withEvidence, RunID: uc.Run.ID})
	})
}

func (d *Deps) readScan(ctx context.Context, p repoParams, b ado.Build) (storage.CIScan, error) {
	vc := d.Cfg.Security.VeracodeCI
	scan := storage.CIScan{Source: veracode.Source, RepoID: p.RepoID, BuildID: b.ID, DefinitionID: b.DefinitionID, DefinitionName: b.DefinitionName,
		Reason: b.Reason, PRNumber: b.PRNumber, SourceBranch: b.SourceBranch, ScannedSHA: strings.ToLower(b.SourceVersion),
		TargetRef: b.PRTargetBranch, BuildResult: b.Result, FinishedAt: b.FinishTime, ScanType: "pipeline-scan-static",
		ArtifactName: vc.ArtifactName, EvidenceStatus: "NO_ARTIFACT", EvidenceNote: "result artifact not published or expired"}
	// Parents of the scanned commit: [target, source head] when the pipeline built the proposed merge.
	if b.SourceVersion != "" {
		c, err := d.ADO.GetCommit(ctx, p.ADORepoID, b.SourceVersion)
		switch {
		case err == nil:
			for _, ps := range c.Parents {
				scan.ParentSHAs = append(scan.ParentSHAs, strings.ToLower(ps))
			}
		case httpx.IsNotFound(err):
			scan.EvidenceNote = "scanned commit no longer retrievable; "
		default:
			return scan, err
		}
	}
	arts, err := d.ADO.ListArtifacts(ctx, b.ID)
	if err != nil {
		if httpx.IsNotFound(err) {
			scan.EvidenceStatus, scan.EvidenceNote = "EXPIRED", "build artifacts no longer retained"
			return scan, nil
		}
		return scan, err
	}
	var container int64
	for _, a := range arts {
		if a.Name == vc.ArtifactName && a.ContainerID != 0 {
			container = a.ContainerID
		}
	}
	if container == 0 {
		return scan, nil
	}
	// One listing tells which files exist, so optional files are never probed with requests that 404.
	items, err := d.ADO.ListContainerItems(ctx, container, vc.ArtifactName)
	if err != nil {
		if httpx.IsNotFound(err) {
			scan.EvidenceStatus, scan.EvidenceNote = "EXPIRED", "artifact content no longer retained"
			return scan, nil
		}
		return scan, err
	}
	present := map[string]bool{}
	for _, it := range items {
		if it.IsFile {
			present[it.Path] = true
		}
	}
	read := func(name string) ([]byte, bool, error) {
		if name == "" || !present[vc.ArtifactName+"/"+name] {
			return nil, false, nil
		}
		data, err := d.ADO.GetContainerFile(ctx, container, vc.ArtifactName+"/"+name, vc.MaxArtifactBytes)
		if err != nil {
			if httpx.IsNotFound(err) || errors.Is(err, httpx.ErrTooLarge) {
				return nil, false, nil
			}
			return nil, false, err
		}
		return data, true, nil
	}
	data, ok, err := read(vc.ResultsFile)
	if err != nil {
		return scan, err
	}
	if !ok {
		scan.EvidenceNote = vc.ResultsFile + " missing from the artifact (only totals or reports available)"
		return scan, nil
	}
	res, perr := veracode.Parse(data)
	if perr != nil {
		scan.EvidenceStatus, scan.EvidenceNote = "UNPARSEABLE", perr.Error()
		return scan, nil
	}
	scan.ArtifactHash = sha256Hex(data)
	scan.ScanID, scan.ScanStatus, scan.EngineVersion, scan.Modules = res.ScanID, res.ScanStatus, res.EngineVersion, res.Modules
	scan.ScanComplete = res.Complete()
	scan.ConfigSig = veracode.ConfigSig(scan.ScanType, res.Modules, "all findings")
	n := len(res.Findings)
	scan.FindingCount = &n
	if !scan.ScanComplete {
		scan.EvidenceStatus, scan.EvidenceNote = "INCOMPLETE_SCAN", "scan status "+res.ScanStatus
		return scan, nil
	}
	scan.EvidenceStatus, scan.EvidenceNote = "OK", ""
	// Policy-filtered subset (count only) and, when the scan ran with a baseline file, the native result.
	var filtered map[string]bool
	if fdata, ok, err := read(vc.FilteredFile); err != nil {
		return scan, err
	} else if ok {
		if fres, ferr := veracode.Parse(fdata); ferr == nil {
			fn := len(fres.Findings)
			scan.PolicyFilteredCount = &fn
			filtered = map[string]bool{}
			for _, f := range fres.Findings {
				filtered[fmt.Sprintf("%s#%d", f.Fingerprint, f.Ordinal)] = true
			}
		}
	}
	if bdata, ok, err := read(vc.BaselineFile); err != nil {
		return scan, err
	} else if ok {
		scan.BaselineArtifactHash = sha256Hex(bdata)
	}
	for _, f := range res.Findings {
		row := storage.CIScanFinding{Fingerprint: f.Fingerprint, Ordinal: f.Ordinal, Severity: f.Severity, CWE: f.CWE}
		if scan.BaselineArtifactHash != "" && filtered != nil {
			isNew := filtered[fmt.Sprintf("%s#%d", f.Fingerprint, f.Ordinal)]
			row.NativeNew = &isNew
		}
		scan.Findings = append(scan.Findings, row)
	}
	return scan, nil
}
