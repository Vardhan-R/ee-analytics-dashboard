# Activity roll-ups: cells, denominators, baselines and personal metric groups

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`, bot rules `bots-v1`.

## Purpose

Turn the per-commit, per-PR and per-review facts into person, subtree, month and repository views that
reconcile exactly, with explicit denominators, a neutral organisation baseline and per-person rules about which
metric groups to show. Activity measures are proxies for recorded activity; they are not productivity scores
and are never ranked.

## Formula

```
cell(actor, UTC month, repository)   = additive sums of that actor's facts in that month and repository
Agg(scope, filter)                   = fold of every cell with actor ∈ scope, month ∈ [from, to], repository ∈ filter

person_months   = |{(actor, month) : commits > 0}|          commit_people = |{actor : commits > 0}|
active_people   = |{actor : commits > 0 or participations > 0}|
contributors    = |{actor : commits > 0 or PRs authored > 0 or PRs completed > 0 or participations > 0}|   (disclosure control only)
repos_touched   = |{repository : commits > 0 or participations > 0}|
months_with_commits = |{month : commits > 0}|

X per active person-month   = Σ X / person_months            (commits, LOC added, removed, net)
Y per active person         = Σ Y / active_people            (PRs completed, participations, approvals, comments)
relative difference         = 100 × (selected − baseline) / baseline
total(manager)              = own work(manager) + Σ subtree(direct report)
```

## Inputs (source fields)

| Field | Use |
|---|---|
| `m_commit.(actor_key, class, person_id, repo_id, month, counted, loc_status, added, removed)` | commit and LOC cells |
| `m_pr.*`, `m_pr_scan.*` | PR cells (opening and completion month), qualifying measures |
| `m_pr_review.(actor_key, approved, comments)` + the PR's `created_at`, `repo_id` | participation cells (opening month) |
| `m_actor.(identity_id, actor_key, class, person_id, method, label, candidates)` | who an identity is |
| `org_snapshot`, `org_member.(person_id, manager_person_id, depth)`, `person.(display_name, job_title)` | hierarchy pinned by the run |
| `identity.(source, external_id, unique_name, entra_object_id, is_container, schema_class)`, `identity_mapping` | identity classification |
| `metric_run.(cutoff, include_root, context)` | cutoff, root rule, repositories, coverage rows |
| `metrics.bots.*`, `organisation.include_root` | bot rules, root inclusion rule |

## Algorithm

### A. Identity classes (`builder.buildActors`) — first matching rule wins

| # | Rule | Class · actor key · method |
|---|---|---|
| 1 | operator mapping `BOT` | `BOT` · `b:…` · `manual` |
| 2 | operator mapping `PERSON` | that person (rule 10); not in the snapshot → `OUTSIDE` · `manual (person not in the organisation snapshot)` |
| 3 | operator mapping `EXTERNAL` | `OUTSIDE` · `manual` |
| 4 | container or group identity | `GROUP` · `g:…` · `group identity` |
| 5 | bot rule matches the identity id, display name or e-mail | `BOT` · `bot_rule:identity_id` / `bot_rule:name` / `bot_rule:email` |
| 6 | ADO identity resolved to an Entra object id | the person with that object id; none in the snapshot → `OUTSIDE` · `e:<object id>` · `entra_object_id` |
| 7 | ADO identity without an object id | e-mail equality with a snapshot mail/UPN: one person → that person (`email`); none → `UNMATCHED`; several → `AMBIGUOUS` with the candidates |
| 8 | Git author e-mail | as rule 7; when unmatched, linked through an ADO identity with the same address that resolved to exactly one object id (`ado_link`) |
| 9 | anything else | `UNMATCHED` · `u:<source>:<external id>` |
| 10 | a snapshot person | in scope → `SUBTREE` · `p:<person id>`; the root when excluded by the root rule → `OUTSIDE` · `r:<person id>` |

Display names are never compared. `BOT` and `GROUP` identities are not human: their commits are not counted and
their comments and votes are not review evidence.

### B. Organisation snapshot and scope (`builder.loadOrg`, `Dataset.loadTree`)

1. Pin the latest complete snapshot taken at or before the cutoff; else the latest partial one (run note); else,
   when the cutoff precedes every snapshot, the earliest one (run note); else none
   (`no organisation snapshot available: every contributor is unmatched`).
2. A member counts towards totals when its depth is ≥ 1, or when `organisation.include_root` is true (**root
   inclusion rule**; default false: the root is the navigation root, its own work is listed with the outside
   contributors and its personal groups are flagged).
3. Historical facts follow the pinned membership: a person's earlier contributions move with them. `/api/meta`
   states this in `membership_note` (`Totals follow organisation membership as of <date>; …`).

### C. Cells and months (`Dataset.loadFacts`)

1. Month axis: contiguous UTC months from the earliest counted commit, PR opening or bug creation to the month
   containing the cutoff. That last month is month-to-date unless the cutoff is exactly a month boundary.
2. Commits → cell of (author, author month, repository): `commits`, and by `loc_status` either `loc_measured`
   with `added` / `removed`, `loc_oversize` or `loc_unavailable`.
3. PRs → `authored` in the creator's opening-month cell; when completed, in the creator's completion-month cell:
   `completed`, the cycle duration, `merged`, reviewed-revision counters, and for qualifying PRs the LOC, review
   iteration and scan counters.
4. Reviews → `participations`, `approvals`, `comments` in the **reviewer's** cell of the PR's opening month.

### D. Folding (`Dataset.Aggregate` and `AggregateByMonth` / `ByRepo` / `ByActor`, `accumulator`)

1. Sum the additive fields of the matching cells; pool the cycle durations.
2. Track distinct actors, (actor, month) pairs, months and repositories exactly as in the formulas.
3. Derive the rates with their N and N/A reasons (`Agg.computeRates`). Medians and ratios always come from the
   pooled facts of the selection.

### E. Scopes

| Scope | Members | Function |
|---|---|---|
| Subtree of a node | everyone below it at any depth, plus the node's own work | `SubtreeScope(n, true)` |
| Own work | the node only (empty for a root excluded by the root rule) | `SelfScope` |
| Organisation baseline | subtree of the root under the root rule | `OrgScope` |
| Outside / unmatched | actors of class `OUTSIDE`, `UNMATCHED`, `AMBIGUOUS` — separate authorised view, never in subtree totals | `OutsideScope`, `Dataset.Outside` |

A leaf has no subtree: its view is always the personal view. Headcount = descendants of the node (1 for a
personal view); organisation headcount = descendants of the root.

### F. Team table and reconciliation (`Dataset.team`, `Dataset.Month`)

Rows: the manager's own work (`own`), one subtree per direct report (`report`), and the `total` computed
independently as the fold over the whole subtree. Because cells are additive and each person is in exactly one
row, own + reports = total for every additive measure. Row state: `active` (commits, PRs authored or completed),
`review_only` (participations only), `none`, `excluded` (a root kept out of totals); the web layer shows
`restricted` instead of rows the viewer role may not see (section I).

### G. Organisation comparison (`CompareActivity`, `diff`, `Dataset.Scope`)

1. Compute the same `Agg` for the organisation scope with the same month range and repository filter.
2. Rates get selected value, baseline and relative difference; absolute counts stay counts
   (`absolute count (not a comparable rate)`).
3. Difference N/A: `selected value not available`, `organisation baseline not available`,
   `organisation baseline is zero`.
4. For subtree views only, `Dataset.Scope` appends quality and security rows: commit-weighted coverage and pass
   rate, bug counts and durations, QA automation coverage and the security measures, against site-wide values.
   A personal view has no Quality or Security row.

### H. Personal metric groups (`Dataset.PersonalGroups`, `streamCoverage`)

Each group is evaluated independently for the person, month range and repository filter.

| Group (`key`) | Activity | Coverage requirement over the filtered repositories |
|---|---|---|
| Commits and commit LOC (`commits`) | ≥ 1 counted commit | stream `commits` has status `OK` or `EMPTY` |
| Pull requests authored (`prs`) | ≥ 1 PR authored or completed | stream `pull-requests` has status `OK` or `EMPTY` |
| Review participation (`reviews`) | ≥ 1 participation | stream `pull-requests` `OK` or `EMPTY` **and** no PR without review history (gaps = 0) |

1. Coverage is complete when every filtered repository has a coverage row for the stream that meets the
   requirement. Otherwise the reason is `coverage partial — <repository>: <status> (<detail>)`, or
   `coverage partial in <n> repositories — e.g. …`; a repository never collected reads `(not collected)`.
2. Identity overrides: an `AMBIGUOUS` identity that lists the person as a candidate makes all three groups
   partial (`an identity that may belong to this person is ambiguous (<method>)`); a root excluded from totals
   gets `the root is excluded from totals by the root inclusion rule`.
3. State: any activity → `visible` (internal zeros stay meaningful); no activity and complete coverage →
   `hidden`; no activity and partial coverage → `unknown` with the reason. A visible group still reports
   `coverage: partial` when applicable.
4. When all three are `hidden` the dashboard prints `No recorded activity for this selection`. Suppression is
   presentation only: stored facts, roster, headcount and subtree totals are unchanged.

### I. Access and disclosure control (web layer — not a metric)

`Agg.contributors` (and `repos[].contributors`) counts the distinct people with any activity in an aggregate. It
is used only to decide what the `viewer` role may see (`internal/web/server.go`); the `people` role sees
everything below, the `admin` role also the outside list.

1. A viewer may open a subtree only when it covers at least `web.min_group_size` people (default 5; descendants
   plus the manager when counted in totals) and is not withheld under rule 3; personal views need the `people` role.
2. Inside an allowed selection, a month, a repository row or a team row produced by more than zero but fewer
   than `min_group_size` contributors is withheld (`restricted`); a selection whose total is that small is refused.
   A withheld repository row keeps its analysis values and refs.
3. Team rows: the manager's own work is always withheld (an excluded root has no own row to protect), as is
   every direct-report subtree below the minimum size; complementary suppression then withholds the smallest remaining subtrees until the withheld rows cover
   at least the minimum number of people, so that nothing can be derived by subtracting visible rows from the total.
4. In the tree, per-person and withheld rates read `restricted: needs the people role`; rates of groups a viewer
   may open are shown without their denominator, and the activity state reads `restricted`.
5. CSV exports apply the same rules and print `restricted`.

## Version

`ee-metrics-1.0.0`. Bot rules and `include_root` are in the configuration hash; operator identity mappings are
effective-dated database state applied at recompute.

## Assumptions

- The organisation tree is the pinned snapshot; managers are traversed even without activity.
- A person "reviews" when they have at least one review participation in the selection.
- Coverage rows describe the state of collection at the time of the run, not per month.

## Inclusion / exclusion

- Subtree totals contain only `SUBTREE` actors. Verified-outside, unmatched and ambiguous contributors are kept
  with their mapping provenance in the outside view (admin role).
- The denominator *active people* includes review-only people and excludes people whose only activity is
  authoring PRs.
- `repos_touched` counts repositories with commits or review participation; a repository where the selection
  only authored or completed PRs still appears as a repository row. `repos_discovered` is every repository known
  to the run, independent of filters.

## Attribution

Commits → author; PRs → creator; reviews → reviewer; subtree → every member at any depth plus the selected
manager's own work, each person exactly once. Quality and security measures attach to teams, repositories and
the organisation, not to cells.

## Missing data

| Situation | Result |
|---|---|
| No commit-active person-month | `no commit-active person-months in this selection` |
| Commits but no line statistics | LOC rates `no commit in this selection has line statistics` |
| Nobody active | per-active-person rates `nobody committed or reviewed in this selection` |
| Empty or zero baseline | difference N/A (never infinity) |
| Unresolved or partial coverage for a person | group `unknown` / `coverage: partial` with the reason |
| No snapshot | no tree; every contributor unmatched |

## Worked examples (synthetic organisation, `scenario_test.go`, cutoff 2026-03-20 12:00 UTC)

One manager's subtree (10 descendants; organisation headcount 13, the root excluded) — `TestSubtreeRollupReconciles`:

| Measure | Value | Note |
|---|---:|---|
| Commits / people committing / person-months / months with commits | 9 / 4 / 7 / 3 | one person active in two months contributes two person-months; merge, bot, outside, ambiguous and namesake commits are not in the subtree |
| Net commit LOC per active person-month | (30,202 − 20,079) / 7 ≈ 1,446 | N = 7 |
| Active people | 6 | 4 committers ∪ 5 reviewers; the product manager who only raised a PR is not included |
| PRs completed per active person | 6 / 6 = 1 | |
| Repositories touched | 2 | |
| Team table | 4 rows (own, two reports, total); own work 1 commit and 1 participation; parts sum to the total for commits, LOC, PRs completed, participations, person-months, qualifying PRs | reconciliation |
| Monthly drill | monthly commits sum to 9; monthly committing people sum to 7 (= person-months); March labelled month-to-date | |
| Repository drill | 2 rows; first repository 8 commits, 6 people | |
| Organisation baseline | 14 commits; `commits` row is a count without difference; `net_per_pm` difference = 100 × (selected − baseline) / baseline | |
| Zero baseline | one repository, January only: baseline and difference N/A | |

Four personas — `TestPersonalMetricGroups`:

| Persona | Groups | Why |
|---|---|---|
| Product manager with no Azure DevOps activity, complete coverage | all three `hidden` → one line `No recorded activity for this selection` | verified inactivity |
| QA engineer who only reviews | `reviews` visible (2 participations, 2 approvals); `commits`, `prs` hidden | any activity shows the group |
| Product manager who raised a PR | `prs` visible with authored 1, completed 0 (meaningful zero); `commits` hidden | |
| Two employees sharing one e-mail address (ambiguous identity) | all three `unknown`, coverage `partial`, reason mentions the ambiguity | unresolved identity cannot prove inactivity |

Filters re-evaluate visibility: an engineer with a +7 −7 commit in March has `commits` visible (net 0) in March
and hidden in February, when `prs` is visible. A failed commit stream in one repository turns the first
persona's `commits` into `unknown` (reason names the repository) while `prs` stays hidden; restricting the filter
to a covered repository hides it again. A PR without retrievable review history makes an empty `reviews` group
`unknown` without affecting `prs`. Throughout, the roster keeps all 14 people and subtree totals are unchanged.

Outside and root — `TestOutsideUnmatchedBotAndRootHandling`: a namesake with a different address stays
`UNMATCHED` (its lines are not in the employee's 3 commits / +155); a shared address is `AMBIGUOUS`; an outside
contributor's Git e-mail is linked through the resolved ADO identity and pooled once (`e:` key); the root's commit
appears only in the outside list; setting `include_root: true` adds exactly one commit to the organisation total
and changes the configuration hash. Membership change — `TestBranchOverrideAndMembershipChange`: after a move
between teams the commits follow the person (3 and 5); a departed person leaves the roster (13) but stays in the
source layer.

## Limitations

- Person-months and active people are activity-defined denominators, not headcount or capacity; part-time,
  leave and work outside the collected repositories are invisible.
- With partial line-stat coverage, LOC per person-month divides measured lines by all commit-active person-months.
- Unmatched identities cannot be tied to anyone: only `AMBIGUOUS` candidates flag a person's groups.
- Membership before the first snapshot is unknown; current membership is applied to all history.
- Coverage is evaluated per repository for the whole run, so one failed repository in the filter turns empty
  groups into `unknown` for every person.
- A person's commits under an unverified e-mail address stay outside their totals until an operator maps the
  identity (`scraper identity map`, then `scraper recompute`).

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Identity classes, snapshot, root rule | `internal/metrics/compute.go` `buildActors`, `isBot`, `loadOrg`, `personActor` | `scenario_test.go` `TestOutsideUnmatchedBotAndRootHandling` |
| Cells, month axis | `internal/metrics/dataset.go` `loadFacts`, `loadTree` | `TestSubtreeRollupReconciles`, `TestBugMeasuresByInitiativeTeamAndSite` (axis starts at the oldest fact) |
| Folding, rates, comparison | `internal/metrics/rollup.go` | `TestSubtreeRollupReconciles`; `algo_test.go` `TestMedianRatioAndRelativeDiff` |
| Scope, team, month, tree views | `internal/metrics/views.go` `Scope`, `team`, `Month`, `Tree`, `repoRows` | `TestSubtreeRollupReconciles`, `TestPersonalMetricGroups` |
| Personal groups | `internal/metrics/views.go` `PersonalGroups`, `streamCoverage` | `TestPersonalMetricGroups` |
| Outside view | `internal/metrics/views_tables.go` `Outside` | `TestOutsideUnmatchedBotAndRootHandling`; `e2e_test.go` |
| Access rules on views | `internal/web/server.go` `guardScope`, `viewerMay`, `withheldReports`, `redactScope`, `redactTeam`, `redactRepos`, `tooFew` | `internal/web/web_test.go` `TestRoleBasedAccessToEmployeeLevelData` |
