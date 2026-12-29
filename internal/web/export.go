package web

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"ee-analytics/internal/metrics"
)

// cell renders a CSV cell and neutralises spreadsheet formula injection.
func cell(v any) string {
	s := fmt.Sprint(v)
	if s != "" && strings.ContainsAny(s[:1], "=+-@\t\r") {
		if _, err := strconv.ParseFloat(s, 64); err != nil { // negative numbers stay numbers
			s = "'" + s
		}
	}
	return s
}

func numCell(n metrics.Num) string {
	if n.V == nil {
		return "N/A"
	}
	return strconv.FormatFloat(*n.V, 'f', 4, 64)
}

func aggHeader() []string {
	return []string{"commits", "commit_people", "person_months", "loc_added", "loc_removed", "loc_net", "loc_measured_commits",
		"prs_authored", "prs_completed", "prs_merged", "reviewed_prs", "revisions_per_reviewed_pr", "one_revision_pct",
		"review_participations", "approvals", "comments", "net_loc_per_active_person_month", "median_cycle_seconds"}
}

func aggCells(a *metrics.Agg) []string {
	if a == nil {
		out := make([]string, len(aggHeader()))
		for i := range out {
			out[i] = "restricted"
		}
		return out
	}
	added, removed, net := cell(a.Added), cell(a.Removed), cell(a.Added-a.Removed)
	if a.Commits > 0 && a.LOCMeasured == 0 {
		added, removed, net = "N/A", "N/A", "N/A" // no commit has line statistics: unknown, not zero
	}
	return []string{cell(a.Commits), cell(a.CommitPeople), cell(a.PersonMonths), added, removed, net,
		cell(a.LOCMeasured), cell(a.Authored), cell(a.Completed), cell(a.Merged), cell(a.ReviewedPRs), numCell(a.Rates.RevisionsPerPR),
		numCell(a.Rates.OneRevisionPct), cell(a.Participations), cell(a.Approvals), cell(a.Comments), numCell(a.Rates.NetPerPM),
		numCell(a.Rates.CycleMedianSeconds)}
}

// exportCSV serves the same data as the JSON endpoints, under the same filters and access rules.
func (s *Server) exportCSV(w http.ResponseWriter, r *http.Request) {
	ds, err := s.dataset(r.Context())
	if err != nil {
		fail(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	view := r.URL.Query().Get("view")
	need := RoleViewer
	switch view {
	case "prs":
		need = RolePeople
	case "outside":
		need = RoleAdmin
	}
	if rank(roleOf(r)) < rank(need) {
		fail(w, http.StatusForbidden, "this export needs the "+need+" role")
		return
	}
	f, err := parseFilter(r, ds)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	var rows [][]string
	meta := fmt.Sprintf("metric run %d, %s, data through %s", ds.RunID, ds.Version, ds.Cutoff.UTC().Format("2006-01-02 15:04 UTC"))
	switch view {
	case "team", "monthly", "repos":
		node, self, err := parseNode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.guardScope(r, ds, node, self); err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return
		}
		v, err := ds.Scope(node, self, f)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		if err := s.redactScope(r, ds, v, f); err != nil {
			fail(w, http.StatusForbidden, err.Error())
			return
		}
		switch view {
		case "team":
			rows = append(rows, append([]string{"row", "name", "title", "headcount", "state"}, aggHeader()...))
			for _, t := range v.Team {
				name, title, head := "Total", "", strconv.Itoa(v.Headcount)
				if t.Node != nil {
					name, title, head = t.Node.Name, t.Node.Title, strconv.Itoa(t.Node.Descendants)
				}
				rows = append(rows, append([]string{t.Kind, cell(name), cell(title), head, t.State}, aggCells(t.Agg)...))
			}
		case "monthly":
			rows = append(rows, append([]string{"month", "month_to_date"}, aggHeader()...))
			for _, m := range v.Monthly {
				rows = append(rows, append([]string{m.Month, strconv.FormatBool(m.Partial)}, aggCells(m.Agg)...))
			}
		default:
			rows = append(rows, []string{"repository", "commits", "prs_merged", "prs_completed", "review_participations", "people", "loc_added",
				"loc_removed", "churn_share_pct", "code_coverage_pct", "unit_tests", "test_pass_pct", "default_ref", "contribution_ref"})
			for _, x := range v.Repos {
				if x.Restricted {
					rows = append(rows, []string{cell(x.Name), "restricted", "restricted", "restricted", "restricted", "restricted", "restricted",
						"restricted", "restricted", numCell(x.Quality.Coverage), numCell(x.Quality.Tests), numCell(x.Quality.PassPct), cell(x.DefaultRef), cell(x.ContribRef)})
					continue
				}
				added, removed := cell(x.Added), cell(x.Removed)
				if x.Commits > 0 && x.LOCCoverage.V != nil && *x.LOCCoverage.V == 0 {
					added, removed = "N/A", "N/A" // no commit of this repository has line statistics: unknown, not zero
				}
				rows = append(rows, []string{cell(x.Name), cell(x.Commits), cell(x.Merged), cell(x.Completed), cell(x.Reviewed), cell(x.People),
					added, removed, numCell(x.ChurnSharePct), numCell(x.Quality.Coverage), numCell(x.Quality.Tests),
					numCell(x.Quality.PassPct), cell(x.DefaultRef), cell(x.ContribRef)})
			}
		}
	case "prs":
		node, _, err := parseNode(r)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		outside := r.URL.Query().Get("membership") == "outside"
		if outside && rank(roleOf(r)) < rank(RoleAdmin) {
			fail(w, http.StatusForbidden, "the outside / unmatched contributor export needs the admin role")
			return
		}
		v, err := ds.PRContributions(node, f, outside)
		if err != nil {
			fail(w, http.StatusBadRequest, err.Error())
			return
		}
		rows = append(rows, []string{"employee", "title", "qualifying_prs", "pr_loc_added", "pr_loc_removed", "pr_loc_net", "prs_with_loc",
			"prs_with_review_history", "average_review_iterations", "average_maximum_review_iterations"})
		for _, x := range v.Rows {
			added, removed, net := cell(x.Added), cell(x.Removed), cell(x.Net)
			if x.LOCMeasured == 0 {
				added, removed, net = "N/A", "N/A", "N/A" // no qualifying PR has line counts: unknown, not zero
			}
			rows = append(rows, []string{cell(x.Name), cell(x.Title), cell(x.QualPRs), added, removed, net,
				cell(x.LOCMeasured), cell(x.ReviewKnown), numCell(x.AvgIterations), numCell(x.AvgMaxIteration)})
		}
	case "initiatives":
		v := ds.Initiatives(f)
		rows = append(rows, []string{"initiative", "name", "raw_bugs", "eligible_resolved", "eligible_unresolved", "excluded", "incomplete",
			"avg_resolved_running_seconds", "resolved_denominator", "avg_ongoing_running_seconds", "ongoing_denominator",
			"median_elapsed_seconds", "raised", "resolved", "open_at_cutoff", "reopened", "reopen_known", "qa_detected", "qa_known"})
		for _, p := range v.Projects {
			b := p.Summary
			rows = append(rows, []string{cell(p.Key), cell(p.Name), cell(b.Raw), cell(b.EligibleResolved), cell(b.EligibleUnresolved), cell(b.Excluded),
				cell(b.Incomplete), numCell(b.ResolvedMeanRunning), cell(b.ResolvedMeanRunning.N), numCell(b.OngoingMeanRunning),
				cell(b.OngoingMeanRunning.N), numCell(b.MedianElapsed), cell(b.Raised), cell(b.Resolved), cell(b.OpenAtCutoff), cell(b.Reopened),
				cell(b.ReopenKnown), cell(b.QADetected), cell(b.QAKnown)})
		}
	case "coverage":
		rows = append(rows, []string{"source", "stream", "scope", "status", "detail", "data_through", "last_success", "sample_size", "gaps"})
		for _, c := range ds.Coverage(true).All {
			through, success, sample := "", "", ""
			if c.DataThrough != nil {
				through = c.DataThrough.UTC().Format("2006-01-02T15:04:05Z")
			}
			if c.LastSuccess != nil {
				success = c.LastSuccess.UTC().Format("2006-01-02T15:04:05Z")
			}
			if c.Sample != nil {
				sample = strconv.FormatInt(*c.Sample, 10)
			}
			rows = append(rows, []string{c.Source, c.Stream, cell(c.Label), c.Status, cell(c.Detail), through, success, sample, cell(c.Gaps)})
		}
	case "outside":
		rows = append(rows, append([]string{"contributor", "class", "mapping"}, aggHeader()...))
		for _, o := range ds.Outside(f) {
			rows = append(rows, append([]string{cell(o.Label), o.Class, cell(o.Method)}, aggCells(o.Agg)...))
		}
	default:
		fail(w, http.StatusBadRequest, "view must be one of team, monthly, repos, prs, initiatives, coverage, outside")
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="engineering-analytics-%s-run%d.csv"`, view, ds.RunID))
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	_ = cw.Write([]string{"# " + meta})
	_ = cw.WriteAll(rows)
	cw.Flush()
}
