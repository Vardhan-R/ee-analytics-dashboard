# Identity mapping and scope

Who is in scope, how an actor in Azure DevOps or Git is tied to a person, and which repositories, bugs and test
cases are collected. The API behaviour these rules rest on is recorded in [`api-findings.md`](api-findings.md).

## 1. Hierarchy discovery

The root is `organisation.evp_email_or_object_id`: a verified e-mail/UPN or an Entra object id.
`evp_display_name_hint` is shown to humans only and is never used for matching.

| Rule | Behaviour (`internal/graph`) |
|---|---|
| Traversal | Breadth-first over `GET /users/{id}/directReports`, following `@odata.nextLink`, through every manager whether or not they have engineering activity. |
| Identity | The visited set is keyed by Entra object id. Every descendant appears exactly once. |
| Duplicate edge | A user reached again under another manager stays under the first one (shallowest depth, then lowest manager id); the extra edge is recorded as `duplicate_edge`. |
| Cycle | An edge back to the root or to an ancestor is recorded as `cycle` and not followed. |
| Non-user objects | Directory objects that are not users (for example contacts) are recorded as `non_user` and not traversed. |
| Missing permission | A 403 on one manager's reports records `permission_denied`, a 404 records `not_found`; the walk continues, and the snapshot is marked **incomplete**. A root that cannot be found or read is a permanent error. |
| Cap | `organisation.max_people` (default 20 000). Reaching it records `truncated` and marks the snapshot incomplete. `scraper probe` sets it to `--max-people` on purpose. |
| Determinism | Each level is fetched by four workers and merged in sorted order: identical directory state gives an identical snapshot. |

Per person the snapshot keeps object id, display name, job title, e-mail, UPN, user type, account-enabled flag
and the manager edge with its depth (root = 0).

### Snapshots and membership history

Graph has no historical manager relationships. Every run that reads Graph stores a full snapshot
(`org_snapshot` + `org_member`), stamped with the run cutoff and flagged complete or incomplete, with its
anomalies. Membership history therefore begins with the first snapshot.

A metric run pins one snapshot (`metric_run.org_snapshot_id`), chosen for its cutoff:

1. the latest **complete** snapshot taken at or before the cutoff;
2. otherwise the latest incomplete one at or before the cutoff (the run is annotated);
3. otherwise, when the cutoff precedes every snapshot, the earliest snapshot (annotated: membership as of that
   date is used);
4. with no snapshot at all, every contributor is unmatched.

An incomplete snapshot never displaces a complete one. The pinned membership is applied to the whole history of
that metric run: contributions made before a person joined the subtree count for them, and someone who left it
is classified outside from the next snapshot on. Their records are kept, so nothing has to be collected again
if they return.

### Forced members and hidden accounts

- `organisation.forced_members`: people (`person`, verified e-mail/UPN or Entra object id) whom the directory places
  outside the root's reporting tree. Each one is attached, together with their own reports, under the configured
  `manager` when the hierarchy is snapshotted. That manager must be in the tree; the root is used when no manager is
  given or the manager is not in the tree (recorded as a `forced_manager_missing` anomaly). Someone already in the
  tree stays under their real manager. `config.example.yaml` carries the operator decision of 2026-11-30: Yash
  Singhal under Laxmi Hima Nutulapati. This takes effect at the next organisation snapshot (`discover` / `backfill`
  / `sync` with the `graph` source).
- `organisation.hidden_display_names`: exact display names of directory accounts, typically service accounts, that
  are left out of the organisation tree on the dashboard and out of the people metrics are attributed to (the
  example lists "Controltower support Jira"). The tree takes effect when the dashboard starts. Attribution changes at
  the next `recompute`, and the setting is part of the metrics configuration hash. A hidden account's commits and
  reviews then count as unmatched contributors.

### Root inclusion rule

`organisation.include_root` (default `false`). The root is always the navigation root of the tree. When the
rule is `false` the root's own activity is kept out of all subtree totals: the root's identities are classified
`OUTSIDE` with a method ending in `(root, excluded by the root inclusion rule)`. When `true` the root counts
like any other member. The rule is stored with every metric run and is part of the metric configuration hash.

## 2. Classifying source identities

Every actor seen in a source is a row in `identity`, keyed by `(source, scope, external_id)`:

| Source | Scope | External id |
|---|---|---|
| `ado` | organisation name | Azure DevOps identity GUID |
| `git` | — | lower-cased author e-mail (`noemail:<name>` when a commit has none) |
| `jira` | — | not created: JIRA account ids are kept on issues only; no JIRA-to-person mapping exists |

Azure DevOps identities are resolved once through the identity service (`ado.identities` stage): the Entra
object id and tenant are read from the identity's properties and descriptor. This is the primary, verified link
to a person.

At every recompute each identity gets exactly one class in `m_actor`. **Display names are never compared.**
The rules are evaluated in this order (`buildActors` in `internal/metrics/compute.go`); the first match wins:

| # | Condition | Class | `method` |
|---:|---|---|---|
| 1 | operator mapping `BOT` | `BOT` | `manual` |
| 2 | operator mapping `PERSON`, person is in the pinned snapshot | `SUBTREE` (`OUTSIDE` for the excluded root) | `manual` |
| 2a | operator mapping `PERSON`, person is not in the pinned snapshot | `OUTSIDE` | `manual (person not in the organisation snapshot)` |
| 3 | operator mapping `EXTERNAL` | `OUTSIDE` | `manual` |
| 4 | identity is a container, or its schema class is `Group` | `GROUP` | `group identity` |
| 5 | bot rule matches: listed Azure DevOps identity id, then name pattern, then e-mail pattern | `BOT` | `bot_rule:identity_id`, `bot_rule:name`, `bot_rule:email` |
| 6 | Azure DevOps identity with a resolved Entra object id that is in the snapshot | `SUBTREE` (`OUTSIDE` for the excluded root) | `entra_object_id` |
| 6a | same, object id not in the snapshot | `OUTSIDE` — verified outside the subtree | `entra_object_id` |
| 7 | Azure DevOps identity without an Entra object id: its unique name is compared with the e-mail and UPN of snapshot members | exactly one match → `SUBTREE` (`OUTSIDE` for the excluded root); several → `AMBIGUOUS`, candidates recorded; none → `UNMATCHED` | `email`; `email: several people share this address`; `none` |
| 8 | Git author: the author e-mail is compared the same way | same outcomes as rule 7 | same |
| 8a | Git author left unmatched by rule 8, and exactly one resolved Azure DevOps identity uses that e-mail as its unique name | `SUBTREE` if that identity's object id is in the snapshot, else `OUTSIDE` | `ado_link` |
| 9 | anything else | `UNMATCHED` | `none` |

Operator mappings (rules 1–3) are the ones effective at the cutoff; the most recent wins. E-mail comparison is
case-insensitive equality against both the `mail` and the `userPrincipalName` of snapshot members; there is no
fuzzy or partial matching.

What each class means downstream:

| Class | In subtree totals | Shown |
|---|---|---|
| `SUBTREE` | yes | everywhere, under the person |
| `OUTSIDE` | no | separate outside/unmatched view (`admin` role) |
| `UNMATCHED` | no | same view; candidates for an explicit mapping |
| `AMBIGUOUS` | no | same view; the candidates' personal coverage is flagged as partial |
| `BOT`, `GROUP` | no | not people: excluded from commit counts, review participation and review rounds |

Bot rules are versioned configuration (`metrics.bots`, version `bots-v1`): name patterns such as
`build service`, `[bot]`, `dependabot`, `renovate`; e-mail patterns such as `noreply@…`; and an explicit list
of Azure DevOps identity ids. Changing them changes the metric configuration hash.

### Reviewing and fixing mappings

`identity list` reads the published metric run, so run `scraper recompute` (or a sync) first.

```sh
./bin/scraper identity list                       # UNMATCHED, AMBIGUOUS and OUTSIDE, most active first (max 500)
./bin/scraper identity list --class UNMATCHED
```

Columns: `ID` (use it below), `SOURCE`, `CLASS`, `COMMITS`, `PRS`, `IDENTITY` (label), `PROVENANCE` (the method).

```sh
./bin/scraper identity map --id 4711 --person jane.doe@example.com     # e-mail, UPN or Entra object id
./bin/scraper identity bot --id 4712                                   # service account or automation
./bin/scraper identity external --id 4713                              # a real person outside the organisation
./bin/scraper recompute                                                # mappings apply at the next recompute
```

- `--person` must match exactly one known person by object id, e-mail or UPN; a display name is not accepted,
  and a value matching several people is refused ("use the Entra object id").
- A new mapping closes the identity's previous one; history stays in `identity_mapping`.
- Each command writes `identity.map`, `identity.bot` or `identity.external` to `audit_log` with the operating
  system user as actor.
- Published metrics do not change until `recompute`.

The dashboard lists outside and unmatched contributors for the `admin` role.

## 3. Azure DevOps scope

| Setting | Meaning |
|---|---|
| `ado.organisation_url` | `https://{org}.visualstudio.com` or `https://dev.azure.com/{org}` (a `DefaultCollection` segment is tolerated). If it is left as a placeholder, organisation and project are inferred from `ado.seed_repository_url`. |
| `ado.project` | The single project that is read. Repositories of any other project are skipped even if the API returned them. |
| `ado.seed_repository_url` | `…/{project}/_git/{repository}`; the repository `scraper probe` restricts itself to. |
| `ado.repository_include` | Optional exact repository names (case-sensitive). Empty = every repository of the project. |
| `ado.repository_exclude` | Exact names to leave out. |

Repositories are rediscovered on every run and each listing is stored (`discovery_snapshot`). The stable key is
the repository GUID, so a rename keeps its history.

| Repository state | How it is detected | Treatment |
|---|---|---|
| `ACTIVE` | listed, has a default branch | full collection |
| `EMPTY` | listed, no default branch | pull-request metadata and review history only; no clone and no scan units; commit coverage `EMPTY` |
| `DISABLED` | flagged disabled by Azure DevOps | not collected; coverage `INACCESSIBLE` |
| `INACCESSIBLE` | was known, no longer returned by a complete listing | marked `no longer listed by the project (deleted or access removed)`; stored history is kept and never read as zero activity |
| failed | a unit of its chain failed | coverage `FAILED` or `PARTIAL` with the first error; retried by the next run. The pull-request checkpoint is held back only by a failed listing, branch or review-history unit; a failing clone or scan shows in the `commits` / `ci-scans` coverage instead |

Deletion and loss of access cannot be told apart from a listing, so both end in `INACCESSIBLE`. A repository
that is still listed but taken out of scope through the include/exclude lists is not flagged: it is simply no
longer collected and its stored data stays as it was. A repository that appears (or reappears) without a
completed backfill gets its own inception backfill.

All pull requests of an in-scope repository are collected, for every target branch and status and whoever the
author is, so branch rules and membership can change later without collecting again. Which pull requests
*qualify* is a metric rule (contribution branch), described in [`metrics/README.md`](metrics/README.md).

## 4. JIRA scope

Each configured scope has a name, its own work units, checkpoint and coverage row. Issues are stored once per
`(site, issue id)`; `jira_issue.scopes` lists every scope that returned an issue.

| Input | Configuration | Resulting scope |
|---|---|---|
| Site search (default) | `jira.bug_scopes: [{name: site-bugs, jql: 'issuetype = Bug'}]` | every bug visible to the account, all projects and modules, including bugs without a module |
| Custom search | `bug_scopes: [{name: …, url: "https://<site>/issues/?jql=…"}]` or `jql:` with the decoded text | that JQL (a trailing `ORDER BY` is removed; the collector adds its own bounds and order); set exactly one of `jql` and `url` per scope |
| Issue seeds | `jira.seed_issue_urls` | the issue is resolved through the API; scope `project-<project id>` with `project = <id> AND issuetype = Bug` |
| Project keys | `jira.additional_project_keys` | the key is resolved to its id; same `project-<project id>` scope |
| QA inventory | `qa.enabled`, `qa.project_key`, `qa.issue_types`, optional `qa.module_ids` | scope `qa`: `project = <id> AND issuetype in (…)`, optionally restricted to module option ids; independent of bug intake |

Scope names may contain letters, digits, dot, underscore and dash and must be unique. The site search works
with empty seed and project lists. An issue is a bug when its type name is `Bug`.

**Supported URL shapes.** All must be HTTPS on the host of `jira.site_url`; anything else is rejected with a
message listing these shapes (the query string is never echoed).

| Kind | Path |
|---|---|
| Issue | `/browse/KEY-123` |
| | `/issues/KEY-123` |
| | `/projects/KEY/issues/KEY-123`, `/jira/software/projects/KEY/issues/KEY-123` |
| | `/jira/software/projects/KEY/boards/N?selectedIssue=KEY-123`, also `/jira/software/c/projects/…` and `…/boards/N/backlog?selectedIssue=…` |
| | `/jira/servicedesk/projects/KEY/queues/custom/N/KEY-123` |
| Search | `/issues/?jql=…` (also `/issues/KEY-123?jql=…`) |
| | `/jira/software/projects/KEY/issues/?jql=…`, `/jira/software/c/projects/KEY/issues/?jql=…` |
| | `/secure/IssueNavigator.jspa?jql=…` |

A saved-filter URL (`?filter=…`) is refused: open the filter, switch to JQL and use that URL or the JQL text.
A malformed seed URL, or one on another host, is a permanent configuration error. A seed issue or project key
that no longer exists or is not visible does not stop the run: it is reported as an `INACCESSIBLE` scope in
coverage (`seed:<KEY>`, `project:<KEY>`) and the other scopes are collected.

**Projects, keys and fields**

- Projects are keyed by their stable id; key changes are recorded in `jira_project_key`, issue key changes in
  `jira_issue_key`. Initiative labels are the current project key; an issue that moved is counted once, under
  its current project.
- Cloud versus Data Center is detected from the server-info endpoint on every run.
- `jira.module_field_ids` names the multi-select "Module" field(s). If a configured field does not exist on the
  site, bug collection continues and the field is reported as `UNAVAILABLE` in coverage. On an issue, modules
  are stored as *unknown* (field absent), *empty* (field present, no value) or a list of option ids.
- `jira.qa_detection_labels` (default `FoundByAutomation`) is matched case-insensitively.
- Status and resolution lists, and the statuses seen per project, are stored for the status mapping
  ([`operations.md`](operations.md#5-jira-status-mapping)).

**Things that disappear**

| Event | Treatment |
|---|---|
| Project no longer listed | `jira_project.status = INACCESSIBLE`; its issues stay stored. If it becomes visible again it owes a new inception backfill. |
| Newly visible project | collected from inception by its own unit during the next sync |
| Issue no longer returned by a scope search | found by reconciliation. Gone for everyone (HTTP 404): removed from every scope, `in_scope = false`, note `deleted or no longer accessible (HTTP 404)`. Still visible: removed from that scope only; it stays in scope while another scope still returns it, otherwise `in_scope = false` with the note `issue type changed to …` or `no longer matched by the scope search` |
| Module changed | the issue stays in the site scope; its module membership, and therefore its team, follows the new value |
| QA case removed from the inventory | marked out of scope with a dated observation |
| Scope search fails | coverage `FAILED` or `PARTIAL`; the stored inventory is left untouched and is not treated as empty |

JIRA answers a deleted issue and an issue the account may no longer see with the same 404, so the two are
recorded together.

## 5. Team mapping

Teams connect JIRA modules, QA modules or whole projects to a node of the organisation tree. They are defined
in the configuration and refer to **stable ids**, never names:

```yaml
teams:
  - key: GC_OPS                         # letters, digits, underscore, dash; unique
    name: "GC-OPS"
    lead: "<VERIFIED_EMAIL_OR_OBJECT_ID>"
    lead_hint: "…"                      # display only
    jira_module_ids: ["10249"]          # option ids of the module field
    qa_module_ids: ["10249"]
    jira_project_keys: []               # optional; resolved to project ids
    effective_from: "2026-01-01"        # optional; RFC 3339 or YYYY-MM-DD
```

| Aspect | Rule |
|---|---|
| Lead verification | `lead` must equal the object id, e-mail or UPN of exactly one known person. No match, several matches or a placeholder leave the team without an organisation node; the reason is stored as the team's provenance. `lead_hint` is never matched. |
| At metric time | The lead must be part of the snapshot pinned by the metric run; otherwise the run notes that the lead is not in the snapshot. |
| Roll-up | A team belongs to every selected node whose subtree contains its lead. Bugs and test cases are attributed to the team, not to the lead as a person. |
| De-duplication | An issue or test case that carries several modules of the selected teams is counted once, by stable issue id. |
| Effective dates | Without `effective_from` a mapping applies since inception; with it, from that instant. Mappings active at the cutoff are used. |
| Unknown project key | skipped rather than guessed |
| Storage | `team` and `team_scope` are replaced from the configuration at every hand-over and by `recompute`; the team settings are part of the metric configuration hash. |

The sample configuration maps `GC_OPS` to module option `10249` and `CT_OPS` to `10300` (ids confirmed by the
probe); whether the "(CT OPS)" sub-module options 14193–14196 belong to CT-OPS is still open, and both leads
are placeholders.

Unmapped bugs are still counted in project and site totals. Until a lead is verified, a team's quality measures
appear on the initiatives view but cannot be attached to an organisation node (blocker 2 in
[`decisions-and-blockers.md`](decisions-and-blockers.md)).
