# Security and credential handling

What the code enforces, what the operator must decide, and what to check before the system leaves a single
workstation. Corporate retention and access policy has not been confirmed yet (blocker 8 in
[`decisions-and-blockers.md`](decisions-and-blockers.md)); the defaults here are: metadata only, local disk,
loopback dashboard.

## 1. Principles

- **Read-only on every source.** One HTTP client package (`internal/httpx`) refuses anything but reads; Git only
  fetches; pipelines are never queued or changed.
- **Names, not values.** Configuration, arguments, logs and stored data never hold a secret.
- **Least privilege** identities, HTTPS only, explicit host allowlists, no redirects.
- **Minimised data.** Text content (titles, descriptions, comments) is not collected.
- **Local by default.** Loopback database, loopback dashboard, no telemetry.

## 2. Credential handling

| Credential | Supplied as | Used for |
|---|---|---|
| Azure DevOps PAT | environment variable named by `ado.token_env` (default `ADO_PAT`) | HTTP Basic with an empty user name; Git fetches |
| JIRA API token | variable named by `jira.token_env` (default `JIRA_API_TOKEN`) plus `jira.email` | HTTP Basic |
| Graph application identity | three variables named by `graph_tenant_id_env`, `graph_client_id_env`, `graph_client_secret_env` | OAuth2 client-credentials token |
| Graph token (bounded probe) | variable named by `graph_access_token_env` | bearer token; cannot be renewed |
| Graph via Azure CLI | `graph_use_az_cli: true` after `az login` | bearer token from `az` |
| SonarQube token | variable named by `sonar.token_env` | HTTP Basic, token as user name |
| Dashboard tokens | variables named in `web.tokens[].env` | bearer token or login cookie |
| Database URL with a password | variable named by `storage.database_url_env` (default `ENGINEERING_EXCELLENCE_DATABASE_URL`) | PostgreSQL connection |

Graph selection order: application identity when all three variables are set, else the token variable, else the
Azure CLI. A selected method that is misconfigured is an error; the scraper never falls through to another
identity silently.

**How the code treats them**

- *Names only in the configuration.* A setting that is not a plain variable name (letters, digits, underscore)
  is rejected at load time — for example a pasted token or a shell command. A value still in `<angle brackets>`
  means "not configured" and disables that feature with a message. Unknown configuration keys are errors.
  The `$(az account get-access-token …)` text shown in the brief is never executed; it is read as
  `graph_use_az_cli: true`.
- *Lazy read.* A secret is read from the environment at the moment a request is built
  (`auth.EnvSecret`), not at start-up, and is not kept in long-lived structures. A missing variable fails
  clearly at first use, naming the variable.
- *Presence only.* `scraper doctor` prints `NAME is set` or `NAME is not set`.
- *No secrets in argv.* API credentials travel only in HTTP headers. Git receives the PAT as an
  `Authorization` header through per-process environment configuration (`GIT_CONFIG_COUNT`,
  `GIT_CONFIG_KEY_n`, `GIT_CONFIG_VALUE_n`) under the key `http.https://<host>/.extraHeader`, so it applies only
  to requests to the repository's host and exists only in the environment of the one Git process that talks to
  the remote (`git fetch`, or a diff that must fetch blobs left out by `git.partial_clone_filter`). It is never
  written to the clone's config or to a credential helper.
- *Azure CLI.* The scraper runs exactly `az account get-access-token --resource-type ms-graph --output json`
  (plus `--tenant <id>` when `graph_az_tenant_id` is set; the id must be a GUID or domain name). The token is
  read from standard output and never printed. On failure only the first line of the CLI's error output is
  reported, redacted.
- *No secrets in stored data.* Client structs carry no credentials, and every string written to
  `raw_payload`, `audit_log`, `coverage.detail` and `work_unit.error` passes through the redactor.
- *URLs.* A URL with embedded credentials (`https://user:pass@…`) is refused in the configuration, by the HTTP
  client and for Git remotes. Azure DevOps clone URLs carry an `org@` user part, which is stripped.

**Redaction (`internal/redact`)** has two layers, applied to log records, error messages, HTTP error snippets
(at most 300 characters of a response body), Git's error output and the stored texts above:

1. *Exact values.* Every secret the process has read is registered together with its URL-escaped form, its
   Base64 form and the Base64 form of the Basic-auth pair. Any occurrence is replaced by `[REDACTED]`.
2. *Patterns.* `Authorization`, `Proxy-Authorization`, `Cookie`, `Set-Cookie` and `X-Api-Key` header lines;
   `Bearer …` and `Basic …` tokens; user information in URLs; query parameters such as `token`, `access_token`,
   `key`, `secret`, `password`, `sig`, `code`; JSON fields such as `"access_token"`, `"client_secret"`,
   `"password"`; anything shaped like a JWT.

The logger is wrapped in a redacting handler, so layer 1 and 2 apply to every message and attribute.

**Least-privilege scopes to request**

| Source | Identity | Scope |
|---|---|---|
| Azure DevOps | personal access token restricted to the organisation | Code: Read, Build: Read, Identity: Read |
| Microsoft Graph | app registration (unattended) or the operator's CLI session (interactive) | `User.Read.All` as application permission with admin consent; the CLI token used in the probe carried it as a delegated scope |
| JIRA | a read-only account with browse access to the projects in scope | an API token of that account |
| SonarQube (not exercised yet) | a user token able to read the mapped projects | read only |

Rotate the tokens on the corporate schedule; an expired PAT surfaces as an authentication failure
(see troubleshooting in [`operations.md`](operations.md)).

**The launcher.** `scripts/run-with-env.zsh` sources `~/.zshrc`, which can run arbitrary commands, so it is for
the operator's own workstation only. It switches tracing off, discards the profile's output, checks the two
variables by name without expanding them into output, and never dumps the environment. For unattended runs
inject the variables from the approved secret store instead.

## 3. Outbound controls

Every HTTP request of the scraper goes through `internal/httpx`, one client per service.

| Control | Rule |
|---|---|
| Host allowlist | Checked before a request is built and before credentials are attached. Azure DevOps: the organisation host and its identity host (`{org}.visualstudio.com` + `{org}.vssps.visualstudio.com`, or `dev.azure.com` + `vssps.dev.azure.com`). JIRA: the host of `jira.site_url`. Graph: `graph.microsoft.com`. Application-identity token: `login.microsoftonline.com`. SonarQube: the host of `sonar.base_url`. Git: the organisation host. |
| Scheme | HTTPS only. Plain HTTP is accepted solely for a loopback address with `allow_insecure_local: true` (mock services in tests). |
| Redirects | Never followed. A 3xx answer is an error naming the target host, so credentials cannot travel to another origin. |
| Methods | `GET` and `HEAD` only. `POST` is allowed for four paths that are reads: JIRA `/rest/api/3/search/jql`, `/rest/api/3/search/approximate-count`, `/rest/api/3/changelog/bulkfetch`, and the Entra token endpoint `/oauth2/v2.0/token`. Anything else fails with `non-read request refused` before any network activity. |
| Size | Responses over 64 MiB (Azure DevOps: 96 MiB) are refused; scan artifact files over `security.veracode_ci.max_artifact_bytes` (32 MiB) are skipped. |
| Scope | Azure DevOps listings are filtered to the configured project; a JIRA seed or search URL must be on the configured site. |
| Proxy | The standard `HTTPS_PROXY` / `NO_PROXY` variables are honoured, also by Git. |

Git is sandboxed (`internal/gitx`): bare clones only, no work tree, no hooks, filters, textconv or external
diff drivers, no submodules; system, user and in-tree configuration and attributes are ignored (`HOME` is an
empty directory, `GIT_CONFIG_GLOBAL=/dev/null`); transports other than HTTPS are disabled; redirects and
credential helpers are off; prompts are disabled; every revision argument must be a full object id and every
ref name is validated; nothing passes through a shell. Repository content is never executed.

There is no telemetry. The process connects only to the source hosts above and to PostgreSQL; `git` and `az`
connect to their own services. The dashboard loads no third-party resource.

## 4. Data minimisation

**Retained**

- *People:* Entra object id, display name, job title, e-mail, UPN, user type, account-enabled flag, and the
  manager edge per snapshot.
- *Source identities:* Azure DevOps identity id, display name, unique name, descriptor, resolved Entra object
  id; Git author and committer name and e-mail; JIRA assignee account id and, in assignee changelog items, the
  display strings JIRA returns.
- *Pull requests:* ids, status, draft flag, refs, commit ids, merge strategy, timestamps, reviewers and votes,
  iterations, thread and comment **metadata** (ids, author, type, timestamps, deleted flag, content length,
  iteration context), vote and push events.
- *Commits:* SHA, tree, parents, author/committer, per-file path, change type and line counts.
- *JIRA:* issue id and key history, project, type, status, resolution, priority, labels, modules, timestamps,
  and changelog items for status, assignee, resolution, project, issue type, labels and module fields.
- *QA cases:* id, key, status, modules, automation option.
- *Scans:* build and scan ids, commit ids, statuses, artifact hash, and per finding the fingerprint, ordinal,
  severity and CWE id. *Feed findings:* id, repository, category, severity, status, dates, metadata.

**Never stored**

- pull-request titles, descriptions and merge messages; comment bodies; commit messages;
- JIRA summaries, descriptions, comments and any field not listed above;
- file contents or diffs in the database;
- text, file name or line of a CI scan finding; scan upload packages (never downloaded);
- the secret of a secret finding: for category `secret`, metadata keys containing `secret`, `match`, `value`,
  `snippet`, `line` or `content` are dropped on import;
- any credential.

The bare clones under `git.data_dir` contain the complete history of each repository, i.e. source code. They are
the most sensitive artefact of the installation; treat the directory like a developer's checkout.

Bug, QA and security measures are stored per issue, repository or team only — never per person.

## 5. Dashboard

| Setting | Default | Effect |
|---|---|---|
| `web.listen` | `127.0.0.1:8787` | bind address |
| `web.auth_mode` | `none` | `none` is accepted **only** with a loopback bind address (validated at load time); otherwise `token`, or `open` (below) |
| `web.open_access_approval` | empty | required for `open`: who approved serving the dashboard without authentication, and when; repeated in a warning at every start |
| `web.tls_cert_file`, `web.tls_key_file` | empty | PEM certificate and key: the dashboard then serves HTTPS only (TLS 1.2+). Required for `open` on a non-loopback address |
| `web.local_role` | `admin` | role of requests in `none` mode |
| `web.tokens[]` | empty | `env` (variable holding a token of at least 16 characters) and `role` |
| `web.min_group_size` | 5 | smallest group whose aggregates the `viewer` role may see |

- **`none` mode.** A request is served only when both the peer address and the `Host` header are loopback
  (`127.0.0.1`, `::1`, `localhost`); anything else gets `403 unauthenticated mode only serves loopback requests`.
  The `Host` check defeats DNS rebinding.
- **`token` mode.** The token is sent as `Authorization: Bearer …`, or exchanged at `/login` for an `HttpOnly`,
  `SameSite=Strict` cookie valid for 8 hours (`Secure` when the request arrived over TLS or with
  `X-Forwarded-Proto: https`). Tokens are compared as SHA-256 digests in constant time. Without a valid token
  API and export requests get `401`, pages are redirected to `/login`.
- **No TLS in the binary.** The server speaks plain HTTP. A non-loopback deployment must sit behind the
  organisation's approved TLS-terminating access layer.
- **Read-only.** Only `GET` and `HEAD` are accepted (plus `POST /login`); everything else is `405`.

**Roles and endpoints** (each role includes the ones above it):

| Role | May use | Restrictions applied |
|---|---|---|
| `viewer` | `/`, `/methodology`, `/static/*`, `/api/meta`, `/api/tree`, `/api/scope`, `/api/month`, `/api/initiatives`, `/api/bugs`, `/api/coverage`, `/api/branches`, `/export.csv?view=team\|monthly\|repos\|initiatives\|coverage` | aggregates only; see "Viewer-role suppression" below |
| `people` | additionally `/api/prs`, `/api/pr-detail` for people in the hierarchy, `/export.csv?view=prs`, individual views and small groups | — |
| `admin` | additionally `/api/outside`, `/api/prs?membership=outside`, `/api/pr-detail` for outside or unmatched contributors, `/export.csv?view=outside` | — |
| none (unauthenticated) | `/healthz`, `/login`; in `token` mode also `/static/*` so the login page can load | `/healthz` returns only status, metric run id, cutoff, data-through instant, age and publication time |

**Viewer-role suppression.** A group's size is the number of people its aggregate covers: a manager's
descendants plus the manager (descendants only for a root excluded from totals).

- *Tree:* names, titles and descendant counts are visible; the per-person activity state is `restricted`; a
  rate is shown only for groups the viewer may open, and without its denominator.
- *Opening a selection* (`/api/scope`, `/api/month`, exports `team`, `monthly`, `repos`) answers `403` for an
  individual (`mode=self` or a node without reports), for a group smaller than `web.min_group_size`, for a group
  withheld by the rule below, and when the selection was produced by at least one but fewer than
  `min_group_size` contributors.
- *Complementary suppression in a team table:* the manager's own row is always withheld, and so is every report
  whose group is below the minimum. If the withheld rows together cover fewer than `min_group_size` people, the
  smallest remaining groups are withheld too until they do — otherwise the visible rows could be subtracted
  from the total. A withheld group cannot be opened either. The reconciled total stays.
- *Few contributors:* months, repositories and team rows produced by at least one but fewer than
  `min_group_size` contributors are returned as `restricted` without values. Because the period total stays
  visible, the withheld months (and likewise the withheld repositories) are widened, fewest contributors first,
  until together they were produced by at least `min_group_size` different people.

**Residual risk.** These rules limit inference; they do not make the data anonymous. Exact aggregates of nested
groups a viewer may open — across levels, filters or months — can still be combined to narrow down small
remainders. Give the `viewer` role to trusted internal audiences only. Initiative, bug, coverage and branch
endpoints carry no per-person data and are not restricted.

**Response hardening**

- `Content-Security-Policy: default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:;
  connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'`
- `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`, `Referrer-Policy: no-referrer`,
  `Cross-Origin-Opener-Policy: same-origin`, `Cache-Control: no-store` on data and pages.
- JSON is encoded with `<`, `>` and `&` escaped; names from source systems are data, never markup.
- **CSV injection guard:** a cell starting with `=`, `+`, `-`, `@`, tab or carriage return is prefixed with an
  apostrophe unless it is a plain number. Exports apply the same filters and role checks as the JSON endpoints:
  withheld rows print `restricted`, and line-count columns print `N/A` rather than `0` when the row has commits
  (or qualifying pull requests) but none with line statistics.
- Request headers are limited to 64 KiB, with read, write and idle timeouts.

`EE_WEB_STATIC_DIR` makes the server read the dashboard assets from a directory instead of the embedded copy.
It is a development aid; leave it unset in any shared deployment. The dashboard keeps no access log of its own.

**Open mode (`web.auth_mode: open`).** Every request, from any address that can reach the listener, gets
`web.local_role` (admin by default): no login, no per-person restriction, no role separation, no record of who
looked. It departs from the shared-deployment checklist below (items 2 and 3) and exists only for an operator who
has recorded an approval in `web.open_access_approval`. It still refuses to run beyond loopback without HTTPS, and
the service stays read-only. Prefer `token` mode for anything wider than a small trusted group.

## 6. Database and clone storage

- **Database.** Local PostgreSQL on `127.0.0.1:5432`, connecting as the local role without a password by
  default. `bootstrap` creates the database if it is absent and never drops or truncates anything. The probe,
  the demo and the tests use separate databases (`<db>_probe`, `<db>_demo`, `ee_test_*`).
- **Clones.** `git.data_dir` (default `var/git`, relative to the configuration file) and every repository
  directory in it are created with mode `0700`. One bare repository per Azure DevOps repository id, plus an
  empty `.home` directory used as Git's `HOME`.
- **Files in the working copy.** `.gitignore` excludes `config.yaml`, `var/`, `bin/`, `.env*` and logs. The
  sample configuration contains no secret.
- **Logs.** The scraper writes logs to standard error only. If a scheduler redirects them to files, protect
  those files like the database: they contain repository names and identity labels, not secrets.
- **Placement.** Keep the database, the clone directory and any backup on approved company infrastructure with
  disk encryption. Do not copy them to personal or third-party storage.

## 7. Retention

What is pruned automatically, and what is a policy decision.

| Data | Behaviour | To reduce it |
|---|---|---|
| Derived metrics (`metric_run`, `m_*`) | automatic: the published run plus the last `metrics.keep_published_runs` (default 5) superseded runs are kept | lower the setting; everything can be recomputed |
| Raw observations (`raw_payload`) | grows with every changed observation | delete superseded versions by age (below) |
| Run history (`sync_run`, `work_unit`) | one run per execution | delete old finished runs (below) |
| Clones (`git.data_dir`) | grow with the repositories | remove a repository's directory while no run is active; the next run fetches it again |
| Hierarchy snapshots (`org_snapshot`, `org_member`) | one per run that reads Graph | keep: they are the only membership history, and metric runs reference them |
| Normalised entities, people, identities | kept, including former employees and repositories that disappeared | by policy only; there is no purge command (see below) |
| Audit log | kept | keep |

Nothing in the pipeline reads `raw_payload` back: metrics use the normalised tables. Deleting raw rows loses
only the record of earlier observed states. Example — remove versions that have been superseded and were last
seen more than 180 days ago, keeping the newest version of every entity:

```sql
BEGIN;
SELECT count(*) FROM raw_payload r
WHERE r.last_observed_at < now() - interval '180 days'
  AND EXISTS (SELECT 1 FROM raw_payload n
              WHERE n.source = r.source AND n.entity_kind = r.entity_kind AND n.entity_key = r.entity_key
                AND n.last_observed_at > r.last_observed_at);
-- review the count, then run the same condition as a DELETE:
DELETE FROM raw_payload r
WHERE r.last_observed_at < now() - interval '180 days'
  AND EXISTS (SELECT 1 FROM raw_payload n
              WHERE n.source = r.source AND n.entity_kind = r.entity_kind AND n.entity_key = r.entity_key
                AND n.last_observed_at > r.last_observed_at);
COMMIT;   -- or ROLLBACK
```

Example — remove finished runs older than a year, never the 20 most recent ones and never an unfinished run
(their work units cascade; checkpoints and collected data are not touched):

```sql
BEGIN;
DELETE FROM sync_run
WHERE status IN ('COMPLETED', 'CANCELLED') AND finished_at < now() - interval '365 days'
  AND id NOT IN (SELECT id FROM sync_run ORDER BY id DESC LIMIT 20);
COMMIT;
```

Run such statements only while no scraper process is active (`SELECT * FROM scope_lock` is empty) and after a
backup. Removing a clone does not remove its stored statistics; commits that no longer exist on the remote
cannot be fetched again, so pull-request diffs still marked `UNAVAILABLE` for that repository stay unavailable.

**Not implemented:** a command that erases one person or one repository across all tables. A request of that
kind needs a reviewed SQL script; raise it with the data owner before the first shared deployment.

## 8. Audit log

`audit_log (id, at, actor, action, subject, detail)` records every operator action that changes interpretation
or recovery state. The actor is the operating-system user name of the person running the CLI (`config` or
`scraper` for automatic entries).

| Action | Written by | Subject |
|---|---|---|
| `contribution_branch.set` | `scraper branch set` | `repo:<id>`; detail holds ref, effective date, reason |
| `jira_status_config.approved` | `scraper jira approve`, or `jira.status_config` in the configuration | `<site>/<project id>`; detail holds version and origin |
| `jira_status_config.reapproved` | `scraper jira approve` with unchanged values (refreshes the approval time) | `<site>/<project id>` |
| `jira_status_config.proposed` | the `jira-config` stage (heuristic proposal) | `<site>/<project id>` |
| `identity.map`, `identity.bot`, `identity.external` | `scraper identity …` | `identity:<id>` |
| `run.abandon` | `scraper runs abandon` | `run:<id>` |
| `locks.release` | `scraper unlock` | `scope_lock`; detail holds `force` and the number released |

```sql
SELECT at, actor, action, subject, detail FROM audit_log ORDER BY id DESC LIMIT 50;
```

Collection runs themselves are recorded in `sync_run` (owning process, start and finish, mode, cutoff,
configuration hash); metric runs in `metric_run` (version, configuration hash, cutoff, trigger, digest).

## 9. Checklist before any shared deployment

The system has been used on one workstation only. Before anyone else can reach it:

1. Corporate retention and access policy for raw observations, clones and employee-level views is confirmed.
2. The dashboard runs with `web.auth_mode: token`, behind the approved access layer providing TLS, user
   authentication and access logging; tokens come from the secret store and are at least 16 characters.
3. Roles are assigned deliberately: `viewer` for aggregates (trusted internal audiences; see the residual risk
   in section 5), `people` for individual and qualifying-PR views, `admin` only for those who review outside
   and unmatched contributors. `web.min_group_size` is agreed.
4. `EE_WEB_STATIC_DIR` is not set; the listener is not exposed to a public network.
5. Graph uses an application identity with `User.Read.All`; the Azure CLI fallback is switched off.
6. The Azure DevOps PAT and the JIRA token belong to read-only service identities, are injected from the vault
   and have a rotation date.
7. The database requires authentication, is reachable only from the host that needs it, and its URL is supplied
   through `ENGINEERING_EXCELLENCE_DATABASE_URL`.
8. The clone directory and backups are on encrypted, approved storage with restricted permissions.
9. A backup and a restore have been exercised ([`operations.md`](operations.md)).
10. Any recurring schedule has been approved by the operator; none is installed by this project.
