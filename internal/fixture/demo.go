package fixture

import (
	"context"
	"fmt"
	"math/rand"
	"time"

	"ee-analytics/internal/config"
	"ee-analytics/internal/storage"
)

var (
	demoFirst = []string{"Avery", "Blake", "Casey", "Devon", "Emery", "Finley", "Gray", "Harper", "Indigo", "Jules", "Kai", "Logan", "Marlow",
		"Noor", "Oakley", "Parker", "Quinn", "Reese", "Sage", "Tatum", "Uma", "Vale", "Wren", "Xen", "Yael", "Zion"}
	demoLast = []string{"Example", "Sample", "Placeholder", "Fixture", "Synthetic", "Mockwell", "Testerson", "Demoir", "Specimen", "Protoype"}
)

// DemoConfig is the metric configuration that matches the synthetic demo data.
func DemoConfig(base *config.Config) *config.Config {
	cfg := *base
	cfg.Jira.SiteURL = "https://jira.example.test"
	cfg.Jira.ModuleFieldIDs = []string{"customfield_mod"}
	cfg.Jira.QADetectionLabels = []string{"FoundByAutomation"}
	cfg.QA.Enabled = true
	cfg.QA.AutomationFieldID = "customfield_auto"
	cfg.QA.InactiveStatusIDs = []string{"st-dropped"}
	cfg.QA.AutomationMap = map[string][]string{"U": {"opt-u"}, "A": {"opt-a"}, "P": {"opt-p"}, "N": {"opt-n"}}
	cfg.Organisation.IncludeRoot = false
	cfg.Teams = nil
	return &cfg
}

// Demo writes a deterministic SYNTHETIC organisation (≈ 45 invented people, 6 repositories, 14 months) and
// returns the configuration to compute its metrics with. It exists to preview and test the dashboard; no
// real person, repository, issue or finding is represented.
func Demo(ctx context.Context, st *storage.Store, cutoff time.Time, base *config.Config) *config.Config {
	rng := rand.New(rand.NewSource(20260101))
	w := New(ctx, st, cutoff)
	cfg := *DemoConfig(base)

	name := func(i int) string {
		return demoFirst[i%len(demoFirst)] + " " + demoLast[(i/len(demoFirst)+i)%len(demoLast)]
	}
	n := 0
	person := func(key, title, mgr string) {
		w.Person(key, name(n)+" (demo)", title, mgr)
		n++
	}
	person("evp", "Executive Vice President, Products (synthetic)", "")
	type team struct {
		lead    string
		devs    []string
		reviews []string
	}
	var teams []team
	var engineers []string
	for d := 0; d < 3; d++ {
		dir := fmt.Sprintf("dir%d", d)
		person(dir, "Director of Engineering", "evp")
		for m := 0; m < 2; m++ {
			lead := fmt.Sprintf("lead%d%d", d, m)
			person(lead, "Engineering Manager", dir)
			t := team{lead: lead}
			for e := 0; e < 4+rng.Intn(2); e++ {
				k := fmt.Sprintf("eng%d%d%d", d, m, e)
				title := "Software Engineer"
				if e == 0 {
					title = "Senior Software Engineer"
				}
				person(k, title, lead)
				t.devs = append(t.devs, k)
				engineers = append(engineers, k)
			}
			qa := fmt.Sprintf("qa%d%d", d, m)
			person(qa, "QA Engineer", lead)
			t.reviews = append(t.reviews, qa)
			if m == 0 {
				person(fmt.Sprintf("pm%d", d), "Product Manager", lead)
			}
			teams = append(teams, t)
		}
	}
	first := time.Date(cutoff.Year(), cutoff.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -13, 0)
	w.Snapshot(first, true)

	repos := []string{"orders-api", "orders-ui", "billing-svc", "platform-lib", "mobile-app", "infra-config"}
	for _, r := range repos {
		w.Repo(r, "refs/heads/main")
		target := "refs/heads/main"
		if r == "orders-ui" || r == "mobile-app" {
			target = "refs/heads/develop" // default and contribution refs differ
		}
		w.ContributionBranch(r, target)
	}
	w.Repo("archive-empty", "")
	w.CoverAll()
	w.Coverage("infra-config", "pull-requests", "OK", "3 pull requests without retrievable review history", 3)

	teamOf := map[string]int{}
	for ti, t := range teams {
		for _, d := range t.devs {
			teamOf[d] = ti
		}
	}
	paths := []string{"src/service/handler.go", "src/service/model.go", "src/ui/View.tsx", "src/ui/state.ts", "internal/store/query.sql",
		"test/handler_test.go", "docs/notes.md", "pkg/client/client.go"}
	prNum := map[string]int64{}
	commitN := 0
	for m := 0; m < 14; m++ {
		monthStart := first.AddDate(0, m, 0)
		for ei, eng := range engineers {
			if rng.Intn(9) == 0 {
				continue // a quiet month
			}
			ti := teamOf[eng]
			home := repos[(ti+ei%2)%len(repos)]
			for c := 0; c < 2+rng.Intn(9); c++ {
				at := monthStart.Add(time.Duration(rng.Intn(27*24)) * time.Hour)
				if !at.Before(cutoff) {
					continue
				}
				repo := home
				if rng.Intn(6) == 0 {
					repo = repos[rng.Intn(len(repos))]
				}
				commitN++
				files := []storage.FileStat{File(paths[rng.Intn(len(paths))], int64(5+rng.Intn(180)), int64(rng.Intn(120)))}
				switch rng.Intn(40) {
				case 0:
					files = append(files, File("package-lock.json", 3000, 2800))
				case 1:
					files = []storage.FileStat{File("data/seed.sql", 40000, 15000)} // above the oversize threshold
				case 2:
					files = append(files, Binary("assets/logo.png"))
				case 3:
					files = []storage.FileStat{File(paths[rng.Intn(len(paths))], 4, int64(200+rng.Intn(400)))} // clean-up: negative net
				}
				w.Commit(CommitSpec{Repo: repo, Label: fmt.Sprintf("c%d", commitN), Author: eng, At: at, Files: files, NoStat: rng.Intn(90) == 0})
			}
			for p := 0; p < rng.Intn(4); p++ {
				created := monthStart.Add(time.Duration(rng.Intn(26*24)) * time.Hour)
				if !created.Before(cutoff) {
					continue
				}
				repo := home
				prNum[repo]++
				num := prNum[repo]
				target := "refs/heads/main"
				if repo == "orders-ui" || repo == "mobile-app" {
					target = "refs/heads/develop"
				}
				if rng.Intn(12) == 0 {
					target = "refs/heads/release/next" // promotion / stacked PRs do not qualify
				}
				closed := created.Add(time.Duration(2+rng.Intn(140)) * time.Hour)
				spec := PRSpec{Repo: repo, Number: num, Creator: eng, Status: "completed", Created: created, Closed: T(closed), Target: target,
					Strategy: []string{"squash", "noFastForward"}[rng.Intn(2)], LOC: &[2]int64{int64(10 + rng.Intn(400)), int64(rng.Intn(200))}}
				if !closed.Before(cutoff) || rng.Intn(15) == 0 {
					spec.Status, spec.Closed, spec.LOC = "active", nil, nil
				}
				if rng.Intn(25) == 0 {
					spec.LOC, spec.LOCStatus = nil, "UNAVAILABLE"
				}
				if spec.Status == "completed" && target == "refs/heads/main" && rng.Intn(3) > 0 {
					commitN++
					label := fmt.Sprintf("merge%d", commitN)
					w.Commit(CommitSpec{Repo: repo, Label: label, Author: eng, At: closed, Merge: true, Files: []storage.FileStat{File("src/merge.go", 1, 1)}})
					spec.MergeLabel = label
				}
				revs := 1 + rng.Intn(4)
				end := closed
				if spec.Closed == nil {
					end = created.Add(48 * time.Hour)
				}
				span := end.Sub(created)
				for r := 0; r < revs; r++ {
					sig := fmt.Sprintf("v%d", r)
					if r > 0 && rng.Intn(6) == 0 {
						sig = fmt.Sprintf("v%d", r-1) // a push that did not change the content
					}
					spec.Revs = append(spec.Revs, Rev{At: created.Add(span * time.Duration(r) / time.Duration(revs+1)), Sig: sig})
				}
				t := teams[ti]
				reviewers := append(append([]string{}, t.devs...), t.reviews...)
				reviewers = append(reviewers, t.lead)
				for r := 0; r < revs; r++ {
					base := created.Add(span * time.Duration(r) / time.Duration(revs+1))
					for k := 0; k < rng.Intn(3); k++ {
						by := reviewers[rng.Intn(len(reviewers))]
						if by == eng {
							continue
						}
						ev := Ev{Kind: "thread", By: by, At: base.Add(time.Duration(1+rng.Intn(5)) * time.Hour)}
						if rng.Intn(3) > 0 {
							ev.Iter = r + 1
						}
						spec.Events = append(spec.Events, ev)
						if rng.Intn(2) == 0 {
							spec.Events = append(spec.Events, Ev{Kind: "reply", By: eng, At: ev.At.Add(30 * time.Minute)})
						}
					}
				}
				if spec.Status == "completed" && rng.Intn(10) > 0 {
					by := reviewers[rng.Intn(len(reviewers))]
					if by != eng {
						spec.Events = append(spec.Events, Ev{Kind: "vote", By: by, At: closed.Add(-time.Hour), Vote: []int{10, 10, 5}[rng.Intn(3)]})
					}
				}
				if rng.Intn(60) == 0 {
					spec.NoDetail = true
				}
				w.PR(spec)
			}
		}
	}

	// ---- JIRA: three initiatives, two mapped teams
	w.Project("P1", "ORD", "Orders (demo)")
	w.Project("P2", "BIL", "Billing (demo)")
	w.Project("P3", "MOB", "Mobile (demo)")
	w.Statuses(map[string][2]string{"open": {"To Do", "new"}, "prog": {"Development In Progress", "indeterminate"}, "qa": {"QA In Progress", "indeterminate"},
		"closed": {"Completed", "done"}, "dup": {"Duplicate", "done"}, "nab": {"Not a Bug", "done"}})
	w.Modules("customfield_mod", map[string]string{"M1": "ORDERS", "M2": "BILLING", "M3": "MOBILE"})
	projects := []string{"P1", "P2", "P3"}
	keys := map[string]string{"P1": "ORD", "P2": "BIL", "P3": "MOB"}
	for i := 0; i < 260; i++ {
		p := projects[rng.Intn(3)]
		created := first.Add(time.Duration(rng.Intn(13*30*24)) * time.Hour)
		if !created.Before(cutoff) {
			continue
		}
		b := BugSpec{ID: fmt.Sprint(5000 + i), Key: fmt.Sprintf("%s-%d", keys[p], 100+i), Project: p, Created: created, Initial: "open",
			Priority: []string{"High", "Medium", "Low"}[rng.Intn(3)], Labels: []string{}}
		switch rng.Intn(5) {
		case 0:
			b.Modules = []string{}
		case 1:
			b.Modules = []string{"M1", "M2"}
		default:
			b.Modules = []string{[]string{"M1", "M2", "M3"}[rng.Intn(3)]}
		}
		if rng.Intn(4) == 0 {
			b.Labels = []string{"FoundByAutomation"}
		}
		at := created
		step := func(to string, days float64) {
			d := time.Duration(days * float64(Day))
			if at.Add(d).Before(cutoff) {
				b.Steps = append(b.Steps, Step{After: d, To: to})
				at = at.Add(d)
			}
		}
		switch rng.Intn(10) {
		case 0:
			step("dup", 1)
		case 1:
			step("nab", 2)
		case 2, 3: // still open
			if rng.Intn(2) == 0 {
				step("prog", 1+float64(rng.Intn(5)))
			}
		default:
			step("prog", 0.5+float64(rng.Intn(4)))
			step("qa", 1+float64(rng.Intn(9)))
			if rng.Intn(5) == 0 {
				step("prog", 1+float64(rng.Intn(3))) // sent back by QA
				step("qa", 1+float64(rng.Intn(4)))
			}
			step("closed", 1+float64(rng.Intn(6)))
			if rng.Intn(9) == 0 {
				step("open", 2+float64(rng.Intn(10))) // reopened
			}
		}
		w.Bug(b)
	}
	w.ApproveStatuses("P1", []string{"qa", "closed", "dup", "nab"}, []string{"closed", "dup", "nab"}, []string{"dup", "nab"}, []string{"R-DUP"})
	w.ApproveStatuses("P2", []string{"qa", "closed", "dup", "nab"}, []string{"closed", "dup", "nab"}, []string{"dup", "nab"}, []string{"R-DUP"})
	// P3 is left without an approved mapping on purpose: its durations show as incomplete.
	w.Team("ORDERS", "Orders team (demo)", "lead00", []string{"M1"}, []string{"M1"})
	w.Team("BILLING", "Billing team (demo)", "lead10", []string{"M2"}, []string{"M2"})

	// ---- QA inventory
	opts := []string{"opt-u", "opt-u", "opt-a", "opt-p", "opt-p", "opt-p", "opt-n", ""}
	for i := 0; i < 320; i++ {
		mod := []string{[]string{"M1", "M2", "M3"}[rng.Intn(3)]}
		status := "st-todo"
		if rng.Intn(25) == 0 {
			status = "st-dropped"
		}
		w.Test(fmt.Sprintf("t%d", i), mod, opts[rng.Intn(len(opts))], status, cutoff.Add(-24*time.Hour))
	}

	// ---- repository analyses (four of six repositories report)
	for ri, r := range repos[:4] {
		cov := 45 + float64(ri*9)
		for m := 2; m < 14; m += 2 {
			at := first.AddDate(0, m, 3)
			if !at.Before(cutoff) {
				continue
			}
			cov += float64(rng.Intn(5)) - 1.5
			w.Analysis(r, fmt.Sprintf("an-%s-%d", r, m), at, F64(cov), I64(int64(300+ri*150+m*12)), F64(96+float64(rng.Intn(4))))
		}
	}

	// ---- security feed: SAST and dependency findings (no secret-scanning feed ⇒ that measure is N/A)
	var findings []storage.Finding
	for i := 0; i < 36; i++ {
		repo := w.RepoID(repos[rng.Intn(4)])
		det := first.Add(time.Duration(rng.Intn(12*30*24)) * time.Hour)
		f := storage.Finding{FindingID: fmt.Sprintf("DEMO-%03d", i), RepoID: &repo, Category: []string{"sast", "sast", "dependency"}[rng.Intn(3)],
			Severity: []string{"critical", "high", "high", "medium", "low"}[rng.Intn(5)], Status: "open", DetectedAt: &det}
		if rng.Intn(3) > 0 {
			fixed := det.Add(time.Duration(3+rng.Intn(70)) * Day)
			if fixed.Before(cutoff) {
				f.Status, f.FixedAt = "fixed", &fixed
			}
		}
		findings = append(findings, f)
	}
	w.Findings("demo-security-feed", []string{"sast", "dependency"}, cutoff.Add(-36*time.Hour), findings...)

	// ---- CI scans: a few qualifying PRs of orders-api have a usable comparison
	alpha := w.RepoID("orders-api")
	for num := int64(1); num <= prNum["orders-api"] && num <= 12; num++ {
		target, source := SHA(fmt.Sprintf("orders-api/pr%d-target", num)), SHA(fmt.Sprintf("orders-api/pr%d-source", num))
		two := 2
		base := []storage.CIScanFinding{{Fingerprint: "fp-a", Severity: 3}, {Fingerprint: "fp-b", Severity: 4}}
		prF := []storage.CIScanFinding{{Fingerprint: "fp-a", Severity: 3}, {Fingerprint: "fp-b", Severity: 4}}
		if num%4 == 0 {
			prF = append(prF, storage.CIScanFinding{Fingerprint: fmt.Sprintf("fp-new-%d", num), Severity: 4})
		}
		n := len(prF)
		var created time.Time
		_ = st.Pool.QueryRow(ctx, `SELECT created_at FROM pull_request WHERE id = $1`, w.PRID("orders-api", num)).Scan(&created)
		if num%3 != 0 { // some PRs have no baseline scan of the exact target commit ⇒ N/A
			w.Scan(storage.CIScan{RepoID: alpha, BuildID: 9000 + num*2, DefinitionID: 7, Reason: "individualCI", ScannedSHA: target, ScanComplete: true,
				ScanStatus: "SUCCESS", ConfigSig: "demo", FinishedAt: T(created.Add(-time.Hour)), ArtifactHash: fmt.Sprintf("base-%d", num),
				FindingCount: &two, Findings: base})
		}
		w.Scan(storage.CIScan{RepoID: alpha, BuildID: 9001 + num*2, DefinitionID: 7, Reason: "pullRequest", PRNumber: num,
			ScannedSHA: SHA(fmt.Sprintf("orders-api/pr%d-proposed", num)), ParentSHAs: []string{target, source}, ScanComplete: true, ScanStatus: "SUCCESS",
			ConfigSig: "demo", FinishedAt: T(created.Add(30 * time.Minute)), ArtifactHash: fmt.Sprintf("pr-%d", num), FindingCount: &n, Findings: prF})
	}
	return &cfg
}
