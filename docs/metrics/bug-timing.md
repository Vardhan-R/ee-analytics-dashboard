# JIRA bug timing, flow and backlog

Part of the [metric catalogue](README.md). Metric version `ee-metrics-1.0.0`.

## Purpose

Describe bugs per initiative (JIRA project / ticket prefix), per mapped team and for the whole site: how many
exist, how long the development side worked on them (time in *running* statuses), how long they took end to
end, how the backlog flows, how many were reopened and how many were found by automation. Nothing is attributed
to an individual: `m_bug` has no person, identity or assignee column (asserted by
`TestBugMeasuresByInitiativeTeamAndSite`).

## Formula

```
running(bug)   = Σ length of every interval, from creation to the cutoff, in which the status is NOT pausing
elapsed(bug)   = resolved_at − created_at          (resolved)      |  cutoff − created_at      (ongoing)
resolved_at    = start of the current terminal streak as of the cutoff (last entry into a terminal status)

resolved mean running = Σ running / N   over eligible, complete bugs whose resolved_at lies in the selected period
ongoing mean running  = Σ running / N   over eligible, complete bugs that are unresolved at the cutoff
median elapsed        = median(elapsed) over eligible, complete bugs whose resolved_at lies in the selected period
raised / resolved     = eligible bugs created / effectively resolved in the selected period (per month and in total)
open at cutoff        = eligible bugs unresolved at the cutoff, whenever they were created
reopened share        = bugs with reopen_count ≥ 1 / eligible bugs with complete history
QA-detected share     = bugs carrying a QA-detection label / eligible bugs with known labels
```

## Inputs (source fields)

| Field | Use |
|---|---|
| `jira_issue.(site, issue_id, key, project_id, is_bug, in_scope, created_at)` | population, stable identity, current project |
| `jira_issue.(status_id, resolution_id, labels, module_ids, priority_name, history_status)` | current values; `NULL` labels/modules = unknown; `history_status` `COMPLETE` / `TRUNCATED` / `MISSING` |
| `jira_change.(changelog_id, item_seq, at, field, from_value, to_value, from_string, to_string)` for `status`, `resolution`, `labels`, module field | timeline replay as of the cutoff (the collector also retains `assignee`, `project` and `issuetype` changes as source data; the metrics do not read them) |
| `jira_status_config.(version, state, pausing_status_ids, terminal_status_ids, excluded_status_ids, excluded_resolution_ids, approved_at)` | the project's classification |
| `jira_project_status.(status_id, first_seen_at)` | statuses the operator could see when approving |
| `jira_resolution.(resolution_id, first_seen_at)` | resolutions that existed when the mapping was approved |
| `jira_status.(status_id, name, category_key)` | names; fallback classification |
| `jira.qa_detection_labels` (default `FoundByAutomation`), `metrics.qa_label_case_sensitive` (false) | QA detection |
| `teams[].jira_module_ids`, `teams[].jira_project_keys`, `teams[].lead` | team mapping |

Derived: `m_bug.(state, resolved_at, eligible, exclusion, duration_status, incomplete_reason, running_seconds,
elapsed_seconds, reopen_count, qa_detected, module_ids, status_id, config_version)`.

## Algorithm

### A. Classification used for a project (`builder.loadStatusConfigs`)

1. The `APPROVED` mapping if one exists; else the latest `PROPOSED` mapping; else a fallback in which the
   statuses of JIRA category `done` are both terminal and pausing. Only an approved mapping yields complete
   durations.
2. A status is **known** when it is listed as pausing, terminal or excluded, or when the project had already
   seen it (`jira_project_status.first_seen_at`) at the moment of approval.
3. A resolution is **known** (approved mappings only) when it is in the excluded set or was first seen on the
   site (`jira_resolution.first_seen_at`) at or before the moment of approval. Mappings that are not approved
   carry no resolution check.

### B. Timer (`metrics.ComputeBug`)

1. Bugs created after the cutoff are not part of the run.
2. Order status transitions by time, then numeric changelog id, then changelog id as text, then item sequence.
3. **Initial status** = `from` of the first transition; with no transition, the current status. It is never
   assumed to be "Open". If it is terminal, `resolved_at` starts at creation.
4. Replay every transition (for the consistency checks), accumulating only up to the cutoff:
   - add the interval since the previous instant to `running` when the status is not pausing — weekends,
     holidays and time before assignment included;
   - terminal → non-terminal: `reopen_count + 1`, `resolved_at` cleared; non-terminal → terminal: `resolved_at`
     = transition time;
   - the first transition after the cutoff freezes the status at the cutoff.
5. Add the final interval up to the cutoff when the status at the cutoff is not pausing.
6. **State**: terminal status at the cutoff → `RESOLVED`, `elapsed = resolved_at − created`; otherwise `ONGOING`,
   `elapsed = cutoff − created`. Terminal statuses must be pausing, so a resolved duration never grows.
7. **Eligibility** (resolved bugs only): status at the cutoff in the excluded statuses → `exclusion =
   status:<id>`; else resolution as of the cutoff (`ValueAsOf` replay of `resolution` changes) in the excluded
   resolutions → `resolution:<id>`. A stale resolution left on a reopened bug is ignored because the bug is not terminal.
8. **Incomplete** (first reason wins; the bug is still counted, but its running time is `NULL`):

   | `incomplete_reason` | Condition |
   |---|---|
   | `status mapping not approved` | no approved mapping for the project |
   | `status history unavailable or truncated` | `history_status` ≠ `COMPLETE` |
   | `empty status id in history` | a transition or the current status without an id |
   | `unclassified status <id>` | approved mapping, status not known (see A.2) |
   | `transition precedes creation` | a transition dated before `created_at` |
   | `history gap: transition from <a> while status was <b>` | `from` does not match the replayed status |
   | `history gap: last transition ends in <a> but current status is <b>` | replay does not end in the current status |
   | `unclassified resolution <id>` | bug terminal at the cutoff, approved mapping, resolution as of the cutoff neither known (see A.3) nor excluded — it may belong to the excluded set and needs the operator |

   The resolution check is made after the replay and only for resolved bugs; a stale unknown resolution on a
   bug that is not terminal is irrelevant. Such a bug stays eligible.

### C. Facts per bug (`builder.buildBugs`)

1. Population: `is_bug AND in_scope AND created_at < cutoff`, one row per `(site, issue_id)`; key changes and
   project moves keep the same row (`jira_issue_key` keeps old keys).
2. `elapsed_seconds` always; `running_seconds` only when complete; `reopen_count` only when the history is
   complete (`NULL` = unknown); `qa_detected` only when labels are known — true when any label as of the cutoff
   (`SetAsOf` replay) matches a configured label, case-insensitively by default; `module_ids` as of the cutoff.

### D. Summary of a set of bugs (`Dataset.SummariseBugs`)

1. De-duplicate by `(site, issue_id)`; count `raw`.
2. Not eligible → `excluded` (+ `excluded_by[reason]`) and nothing else.
3. Eligible: count `incomplete` (+ `incomplete_by[reason]`); `raised` when created in the period; reopen and QA
   numerators and known-field denominators.
4. Resolved: `eligible_resolved`; when `resolved_at` is in the period → `resolved`, and — only if the bug's
   duration data is complete — its elapsed time joins the median and its running time joins the resolved mean
   (an unreliable history gives an unreliable resolution instant).
5. Ongoing: `eligible_unresolved`, `open_at_cutoff`; running time joins the ongoing mean if complete.
6. Means and median carry their own N; empty → N/A (reasons under Missing data).

### E. Grouping and team mapping

| Scope | Selection | Function |
|---|---|---|
| Initiative | bugs whose **current** `project_id` is the project (current-project grouping policy) | `BugsOfProject` |
| Team | bugs with a module (as of the cutoff) among the team's `jira_module_ids`, or a project among its `jira_project_keys`, for scopes effective at the cutoff | `BugsOfTeams` |
| Subtree of the organisation | union of the teams whose lead is the selected person or below, de-duplicated by issue id — a bug in two mapped modules counts once at the common ancestor | `TeamsUnder`, `Dataset.quality` |
| Site / organisation root | every bug, including bugs without a module value or module field | `AllBugs` |

A team's lead is accepted only as a verified e-mail/UPN or Entra object id matching exactly one person; the lead
places the team in the hierarchy and never receives the bugs as a person. Personal views carry no bug measures
(`quality and security measures exist only at initiative, team, repository or organisation scope`); a subtree
without a mapped team shows `no team scope is mapped to this subtree`.

## Approving a status mapping (operator)

```sh
scraper jira statuses                      # projects, bug counts, mapping state (APPROVED / PROPOSED / NONE)
scraper jira statuses --project KEY        # statuses seen in the project, with category and the current proposal; resolutions
scraper jira approve --project KEY         # approve the mapping exactly as shown
scraper jira approve --project KEY --pausing 10534,10036,10019 --terminal 10036,10019 --excluded-status 10019 --excluded-resolution 10002
scraper recompute                          # apply to the published metrics
```

- A list flag that is not given keeps its current value (approved or proposed); a flag given with an empty value
  clears that list. A project without any mapping needs at least `--pausing` and `--terminal`.
- Contradictory mappings are rejected (`StatusConfig.Validate`): every terminal status must be pausing and every
  excluded status must be terminal.
- The proposal is heuristic (`collect.handleJiraConfig`): category `done` → terminal and pausing; names matching
  QA / test / UAT / review / verification / "ready for" / deploy / complete / done / resolved / closed / released
  → pausing; terminal names or resolution names matching duplicate / cancel / won't fix-do / not a bug /
  no action / declined / invalid / cannot reproduce / rejected / as designed → excluded. It stays `PROPOSED`
  until approved. An explicit `jira.status_config` entry in the configuration is stored as `APPROVED` (origin
  `config`) at the next run, unless the project's current approval was given with `scraper jira approve`
  (origin `operator`), which wins over the file.
- Approvals are versioned and audited; `m_bug.config_version` records the version used.
- **Re-approval.** Approving with unchanged values keeps the version and refreshes the approval instant
  (`storage.ReapproveStatusConfig`, audited as `jira_status_config.reapproved`). Statuses and resolutions first
  seen since the previous approval then count as classified as shown, and stop being reported as
  `unclassified status <id>` / `unclassified resolution <id>` after the next recompute. To classify a new status
  or resolution differently, pass the changed list instead.

## Version

`ee-metrics-1.0.0`; per-project mapping version in `m_bug.config_version`. QA labels, label case sensitivity,
module field ids and team mappings are part of the configuration hash; status mappings are database state.

## Assumptions

- A status is either running or pausing for the whole project; workflows differ per project and are never
  assumed identical.
- Outcomes such as *Duplicate* or *Not a Bug* may be modelled as statuses rather than resolutions (observed
  live), hence exclusion by status as well as by resolution.
- Changelog timestamps are instants (stored in UTC); calendar time is counted in full.

## Inclusion / exclusion

- Included: every accessible issue of a bug issue type matched by the configured scopes, once per stable id.
- Excluded from every flow, mean, median and share (shown as `excluded`): bugs that are terminal at the cutoff
  with an excluded status or excluded resolution.
- Excluded from the two running-time means and from the median: incomplete bugs. They remain in raw, eligible,
  raised, resolved and open, and their `elapsed_seconds` is still stored for the drill-down.
- Not counted: non-bug issue types; issues that left the scope (deleted, access lost, type changed).

## Attribution

Initiative, mapped team, organisation subtree or site. Raised → creation month; resolved, resolved mean and
median → month of the effective resolution; open, ongoing mean, reopened, QA-detected → as of the reporting
cutoff. A reopened ticket is one ticket: it moves from the resolved to the ongoing population on reprocessing.

## Missing data

| Measure | N/A reason |
|---|---|
| Resolved mean | `no eligible resolved bug with a complete duration in this selection` |
| Ongoing mean | `no eligible unresolved bug with a complete duration` |
| Median elapsed | `no eligible resolution with a complete history in this selection` |
| Reopened, QA-detected | shown with their known-field denominators (`reopen_known`, `qa_known`); unknown bugs are outside both |
| Team scope missing | `no team scope is mapped to this subtree` |

## Worked examples

**7 days of 11** (`TestBugSevenOfElevenDays`; pausing = QA Review, Ready, Resolved, Closed, Duplicate):

| Status | Days | Timer |
|---|---:|---|
| Open | 2 | runs |
| In Progress | 3 | runs |
| QA Review | 4 | paused |
| Reopened | 2 | runs |
| Closed | — | terminal |

Running 7 days, elapsed 11 days, state `RESOLVED`, `reopen_count = 0` (QA Review → Reopened is not a terminal
reopen). Evaluated 40 days after creation the result is unchanged; the span contains a weekend, counted in full.

| Case (`TestBugTimerBehaviours`, cutoff 30 days after creation) | Result |
|---|---|
| Open 5 d → Assigned 1 d → In Progress | ongoing, running 30 d, elapsed 30 d |
| first transition QA Review → In Progress after 3 d | running 27 d (initial status reconstructed, 3 d paused) |
| no transition, current status QA Review | running 0, ongoing, complete |
| Open 2 d → Resolved 3 d → Reopened 1 d → Closed 4 d → Reopened 2 d → Resolved | resolved, running 5 d, elapsed 12 d, 2 reopens; as of day 11: ongoing, running 4 d, no `resolved_at` |
| Open 6 d → QA Review, still there | running 6 d, elapsed 30 d |
| Closed with excluded resolution | not eligible, `resolution:R-DUP` |
| in excluded status | not eligible, `status:dup` |
| reopened with a stale excluded resolution | eligible, ongoing, 1 reopen |
| unknown status | incomplete, `unclassified status mystery` |
| two transitions at the same instant, changelog ids 9 and 10 | ordered 9 then 10; complete, running 2 d |

| Case (`TestUnknownResolutionIsFlagged`; known resolutions R-DONE, R-DUP, R-WONTFIX) | Result |
|---|---|
| closed with resolution R-NEW, first seen after approval | resolved, eligible, incomplete: `unclassified resolution R-NEW` |
| closed with resolution R-DONE | complete |
| still open with a stale R-NEW | complete (not terminal, so not checked) |

**Synthetic site** (`TestBugMeasuresByInitiativeTeamAndSite`): 8 bugs (a Story is not counted). Excluded 2
(`status:dup` 1, `resolution:R-DUP` 1); eligible resolved 2, unresolved 4; incomplete 2 (one truncated history,
one project without approved mapping). Resolved mean 7 days (n = 1); ongoing mean n = 3; median elapsed 11 days
(n = 1: the resolved bug with a truncated history has no trustworthy resolution instant and is left out);
raised 6, resolved 2, open 4; reopened 1 of 5 known; QA-detected 2 of 5 known (a
lower-case label variant matches). Period January–March: raised 5, open at cutoff still 4. Teams: module M1 → 5
bugs, M2 → 2, their common manager 6 (one bug is in both), site 8. After a module change of one bug: 4 and 3,
site still 8; after a key change the same issue id keeps both keys.

## Limitations

- Until a project's mapping is approved, state, eligibility, flows, reopen counts and elapsed times of its bugs
  rest on the proposal or the category fallback; the running-time means and the median are withheld.
- The counts `resolved` and `eligible_resolved` include resolved bugs with incomplete duration data, so they can
  exceed the N of the resolved mean and of the median.
- Grouping uses the bug's current project, not the project as of the cutoff.
- Open at cutoff, ongoing mean, reopened and QA-detected are as of the reporting cutoff even when the selected
  period ends earlier; the resolved mean and median follow the selected period.
- Resolutions are known per site (first seen anywhere on the site), statuses per project. Unknown resolutions
  are only checked for approved mappings; under a proposal they are treated as not excluded.
- `reopen_count` needs a complete history but not an approved mapping.
- Deleted and no-longer-visible issues are indistinguishable (both HTTP 404) and are detected only by reconciliation.

## Where in the code / tests

| Topic | Code | Tests |
|---|---|---|
| Timer, as-of replay, validation | `internal/metrics/bugtimer.go` `ComputeBug`, `ValueAsOf`, `SetAsOf`, `StatusConfig.Validate` | `algo_test.go` `TestBugSevenOfElevenDays`, `TestBugTimerBehaviours`, `TestUnknownResolutionIsFlagged`, `TestContradictoryStatusConfigIsRejected`, `TestValueAsOf` |
| Facts, mapping selection | `internal/metrics/compute_quality.go` `buildBugs`, `loadStatusConfigs` | `scenario_test.go` `TestBugMeasuresByInitiativeTeamAndSite` |
| Summaries, teams, de-duplication | `internal/metrics/rollup_quality.go` `SummariseBugs`, `BugsOfTeams`, `TeamsUnder`; `views_tables.go` `Initiatives`, `BugList` | same; `e2e_test.go` (module change, newly visible project) |
| Retained history, proposal | `internal/collect/jira.go` `toStorageIssue`, `handleJiraConfig` | `e2e_test.go` `TestEndToEndBackfillSyncAndRecovery` |
| Approval commands | `cmd/scraper/admin.go` `jira`; `internal/storage/git_jira.go` `PutStatusConfig`, `ReapproveStatusConfig`, `SaveJiraMetadata` (`first_seen_at`); migration `0004` | — |
