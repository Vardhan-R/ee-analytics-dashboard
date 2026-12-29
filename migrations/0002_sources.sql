-- 0002_sources: layer 2, normalised entities.
-- Every mutable entity carries observed_at; upserts never let an older observation overwrite a newer one.

-- ---------------------------------------------------------------- organisation
CREATE TABLE person (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id       text        NOT NULL,
    object_id       text        NOT NULL,          -- Entra object id (stable)
    display_name    text        NOT NULL DEFAULT '',
    job_title       text        NOT NULL DEFAULT '',
    mail            text        NOT NULL DEFAULT '',
    upn             text        NOT NULL DEFAULT '',
    user_type       text        NOT NULL DEFAULT '',
    account_enabled boolean,
    first_seen_at   timestamptz NOT NULL,
    last_seen_at    timestamptz NOT NULL,
    observed_at     timestamptz NOT NULL,
    UNIQUE (tenant_id, object_id)
);
CREATE INDEX person_mail_idx ON person (lower(mail));
CREATE INDEX person_upn_idx ON person (lower(upn));

CREATE TABLE org_snapshot (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    tenant_id      text        NOT NULL,
    root_person_id bigint      NOT NULL REFERENCES person (id),
    taken_at       timestamptz NOT NULL,
    run_id         bigint,
    complete       boolean     NOT NULL,
    person_count   int         NOT NULL,            -- descendants, root excluded
    anomalies      jsonb       NOT NULL DEFAULT '[]'
);
CREATE INDEX org_snapshot_taken_idx ON org_snapshot (taken_at DESC);

-- One row per person per snapshot, root included with depth 0 and NULL manager.
CREATE TABLE org_member (
    snapshot_id       bigint NOT NULL REFERENCES org_snapshot (id) ON DELETE CASCADE,
    person_id         bigint NOT NULL REFERENCES person (id),
    manager_person_id bigint REFERENCES person (id),
    depth             int    NOT NULL,
    PRIMARY KEY (snapshot_id, person_id)
);
CREATE INDEX org_member_manager_idx ON org_member (snapshot_id, manager_person_id);

-- Source identities. scope: ADO organisation, JIRA site, '' for git author e-mails.
CREATE TABLE identity (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source          text        NOT NULL CHECK (source IN ('ado','git','jira')),
    scope           text        NOT NULL,
    external_id     text        NOT NULL,          -- ado: identity guid; git: lower-cased e-mail; jira: account id
    display_name    text        NOT NULL DEFAULT '',
    unique_name     text        NOT NULL DEFAULT '',  -- e-mail/UPN-like value reported by the source
    descriptor      text        NOT NULL DEFAULT '',
    entra_object_id text,                            -- verified through the ADO identity service
    tenant_id       text,
    is_container    boolean     NOT NULL DEFAULT false,
    schema_class    text        NOT NULL DEFAULT '',
    resolve_status  text        NOT NULL DEFAULT 'PENDING' CHECK (resolve_status IN ('PENDING','RESOLVED','NOT_FOUND','NOT_APPLICABLE')),
    resolved_at     timestamptz,
    first_seen_at   timestamptz NOT NULL,
    last_seen_at    timestamptz NOT NULL,
    UNIQUE (source, scope, external_id)
);
CREATE INDEX identity_entra_idx ON identity (entra_object_id);
CREATE INDEX identity_unique_name_idx ON identity (lower(unique_name));

-- Explicit operator mappings/overrides (automatic matches are derived at metric time and stored with provenance).
CREATE TABLE identity_mapping (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    identity_id    bigint      NOT NULL REFERENCES identity (id),
    kind           text        NOT NULL CHECK (kind IN ('PERSON','BOT','EXTERNAL')),
    person_id      bigint      REFERENCES person (id),
    provenance     text        NOT NULL,
    created_by     text        NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now(),
    effective_from timestamptz NOT NULL DEFAULT '-infinity',
    effective_to   timestamptz,
    CHECK ((kind = 'PERSON') = (person_id IS NOT NULL))
);
CREATE INDEX identity_mapping_idx ON identity_mapping (identity_id, effective_from);

-- ---------------------------------------------------------------- Azure DevOps
CREATE TABLE repo (
    id            bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    org           text        NOT NULL,
    project_id    text        NOT NULL,
    project_name  text        NOT NULL,
    ado_repo_id   text        NOT NULL,
    name          text        NOT NULL,
    default_ref   text,                              -- NULL for empty repositories
    size_bytes    bigint      NOT NULL DEFAULT 0,
    web_url       text        NOT NULL DEFAULT '',
    remote_url    text        NOT NULL DEFAULT '',
    status        text        NOT NULL CHECK (status IN ('ACTIVE','EMPTY','DISABLED','INACCESSIBLE','DELETED')),
    status_detail text        NOT NULL DEFAULT '',
    first_seen_at timestamptz NOT NULL,
    last_seen_at  timestamptz NOT NULL,
    observed_at   timestamptz NOT NULL,
    UNIQUE (org, ado_repo_id)
);

-- Effective-dated default ref (as observed; history starts at first observation).
CREATE TABLE repo_default_ref (
    repo_id        bigint      NOT NULL REFERENCES repo (id),
    ref            text        NOT NULL,
    effective_from timestamptz NOT NULL,
    effective_to   timestamptz,
    PRIMARY KEY (repo_id, effective_from)
);

-- Contribution branch: persisted configuration, effective-dated, inferred once or set manually.
CREATE TABLE contribution_branch (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repo_id        bigint      NOT NULL REFERENCES repo (id),
    ref            text        NOT NULL,
    effective_from timestamptz NOT NULL DEFAULT '-infinity',
    effective_to   timestamptz,
    origin         text        NOT NULL CHECK (origin IN ('inferred','manual')),
    reason         text        NOT NULL DEFAULT '',
    created_by     text        NOT NULL,
    created_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX contribution_branch_idx ON contribution_branch (repo_id, effective_from);

-- Every inference attempt with its evidence (distribution of completed-PR targets).
CREATE TABLE branch_inference (
    id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repo_id      bigint      NOT NULL REFERENCES repo (id),
    run_id       bigint,
    at           timestamptz NOT NULL,
    status       text        NOT NULL CHECK (status IN ('OK','TIE','SMALL_SAMPLE','EMPTY')),
    inferred_ref text,
    sample       int         NOT NULL,
    distribution jsonb       NOT NULL,
    default_ref  text,
    applied      boolean     NOT NULL DEFAULT false,
    note         text        NOT NULL DEFAULT ''
);
CREATE INDEX branch_inference_idx ON branch_inference (repo_id, at DESC);

CREATE TABLE pull_request (
    id                    bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    repo_id               bigint      NOT NULL REFERENCES repo (id),
    pr_number             bigint      NOT NULL,
    status                text        NOT NULL,
    is_draft              boolean     NOT NULL DEFAULT false,
    creator_identity_id   bigint      REFERENCES identity (id),
    closed_by_identity_id bigint      REFERENCES identity (id),
    created_at            timestamptz NOT NULL,
    closed_at             timestamptz,
    source_ref            text        NOT NULL DEFAULT '',
    target_ref            text        NOT NULL DEFAULT '',
    merge_status          text        NOT NULL DEFAULT '',
    merge_strategy        text        NOT NULL DEFAULT '',
    last_merge_source_sha text        NOT NULL DEFAULT '',
    last_merge_target_sha text        NOT NULL DEFAULT '',
    last_merge_commit_sha text        NOT NULL DEFAULT '',
    observed_at           timestamptz NOT NULL,
    -- detail = iterations + threads + comments + vote events
    detail_status         text        NOT NULL DEFAULT 'NONE' CHECK (detail_status IN ('NONE','COMPLETE','UNAVAILABLE')),
    detail_observed_at    timestamptz,
    detail_error          text        NOT NULL DEFAULT '',
    threads_last_updated  timestamptz,
    detail_due_run        bigint,                 -- run that scheduled a detail (re-)fetch for this PR
    UNIQUE (repo_id, pr_number)
);
CREATE INDEX pull_request_closed_idx ON pull_request (repo_id, status, closed_at);
CREATE INDEX pull_request_created_idx ON pull_request (repo_id, created_at);

-- Current reviewer state (vote as of observation).
CREATE TABLE pr_reviewer (
    pull_request_id bigint  NOT NULL REFERENCES pull_request (id) ON DELETE CASCADE,
    identity_id     bigint  NOT NULL REFERENCES identity (id),
    vote            int     NOT NULL,
    is_required     boolean NOT NULL DEFAULT false,
    is_container    boolean NOT NULL DEFAULT false,
    has_declined    boolean NOT NULL DEFAULT false,
    PRIMARY KEY (pull_request_id, identity_id)
);

CREATE TABLE pr_iteration (
    pull_request_id    bigint      NOT NULL REFERENCES pull_request (id) ON DELETE CASCADE,
    iteration_id       int         NOT NULL,
    created_at         timestamptz NOT NULL,
    reason             text        NOT NULL DEFAULT '',
    source_sha         text        NOT NULL DEFAULT '',
    target_sha         text        NOT NULL DEFAULT '',
    common_sha         text        NOT NULL DEFAULT '',
    author_identity_id bigint      REFERENCES identity (id),
    -- signature of the PR content (sorted path/changeType/blob ids vs. base); NULL when not determinable
    content_sig        text,
    sig_status         text        NOT NULL DEFAULT 'UNKNOWN' CHECK (sig_status IN ('OK','UNKNOWN','TOO_LARGE')),
    change_count       int,
    PRIMARY KEY (pull_request_id, iteration_id)
);

-- Human discussion threads and system threads (votes, pushes); bodies are never stored.
CREATE TABLE pr_thread (
    pull_request_id   bigint      NOT NULL REFERENCES pull_request (id) ON DELETE CASCADE,
    thread_id         bigint      NOT NULL,
    published_at      timestamptz NOT NULL,
    last_updated_at   timestamptz,
    thread_type       text        NOT NULL DEFAULT '',   -- '' = human discussion
    is_deleted        boolean     NOT NULL DEFAULT false,
    status            text        NOT NULL DEFAULT '',
    has_file_context  boolean     NOT NULL DEFAULT false,
    iter_first        int,
    iter_second       int,
    orig_iter_first   int,
    orig_iter_second  int,
    change_tracking_id int,
    vote_result       int,                                -- VoteUpdate threads
    actor_identity_id bigint      REFERENCES identity (id), -- voter / pusher for system threads
    ref_new_head_sha  text        NOT NULL DEFAULT '',
    PRIMARY KEY (pull_request_id, thread_id)
);

CREATE TABLE pr_comment (
    pull_request_id        bigint      NOT NULL,
    thread_id              bigint      NOT NULL,
    comment_id             int         NOT NULL,
    parent_comment_id      int         NOT NULL DEFAULT 0,
    author_identity_id     bigint      REFERENCES identity (id),
    comment_type           text        NOT NULL DEFAULT '',
    published_at           timestamptz NOT NULL,
    last_updated_at        timestamptz,
    last_content_update_at timestamptz,
    is_deleted             boolean     NOT NULL DEFAULT false,
    content_length         int         NOT NULL DEFAULT 0,
    PRIMARY KEY (pull_request_id, thread_id, comment_id),
    FOREIGN KEY (pull_request_id, thread_id) REFERENCES pr_thread (pull_request_id, thread_id) ON DELETE CASCADE
);
CREATE INDEX pr_comment_author_idx ON pr_comment (author_identity_id);

-- ---------------------------------------------------------------- git (native clone)
CREATE TABLE repo_git_state (
    repo_id         bigint      PRIMARY KEY REFERENCES repo (id),
    last_fetch_at   timestamptz,
    fetch_status    text        NOT NULL DEFAULT 'NONE' CHECK (fetch_status IN ('NONE','OK','FAILED','DISABLED','EMPTY')),
    fetch_error     text        NOT NULL DEFAULT '',
    default_ref     text,
    default_tip_sha text,                              -- last fully processed tip of the default ref
    processed_at    timestamptz
);

CREATE TABLE git_commit (
    repo_id         bigint      NOT NULL REFERENCES repo (id),
    sha             text        NOT NULL,
    tree_sha        text        NOT NULL DEFAULT '',
    parent_shas     text[]      NOT NULL DEFAULT '{}',
    author_name     text        NOT NULL DEFAULT '',
    author_email    text        NOT NULL DEFAULT '',
    author_at       timestamptz NOT NULL,
    committer_name  text        NOT NULL DEFAULT '',
    committer_email text        NOT NULL DEFAULT '',
    committer_at    timestamptz NOT NULL,
    author_identity_id bigint   REFERENCES identity (id),
    observed_at     timestamptz NOT NULL,
    PRIMARY KEY (repo_id, sha)
);
CREATE INDEX git_commit_author_idx ON git_commit (author_identity_id);

-- Reachability of commits from a ref, reconciled after force-pushes / default-branch changes.
CREATE TABLE commit_ref (
    repo_id       bigint      NOT NULL,
    ref           text        NOT NULL,
    sha           text        NOT NULL,
    first_seen_at timestamptz NOT NULL,
    removed_at    timestamptz,                         -- set when no longer reachable
    PRIMARY KEY (repo_id, ref, sha),
    FOREIGN KEY (repo_id, sha) REFERENCES git_commit (repo_id, sha)
);

-- Whole-commit diff measurement against the first parent (empty tree for root commits).
CREATE TABLE commit_stat (
    repo_id        bigint      NOT NULL,
    sha            text        NOT NULL,
    status         text        NOT NULL CHECK (status IN ('MEASURED','UNAVAILABLE','ERROR')),
    diff_base      text        NOT NULL,               -- 'first-parent' | 'empty-tree'
    diff_base_sha  text        NOT NULL DEFAULT '',
    total_added    bigint,
    total_removed  bigint,
    file_count     int,
    diff_config    text        NOT NULL,
    source         text        NOT NULL DEFAULT 'git-numstat',
    reason         text        NOT NULL DEFAULT '',
    measured_at    timestamptz NOT NULL,
    PRIMARY KEY (repo_id, sha),
    FOREIGN KEY (repo_id, sha) REFERENCES git_commit (repo_id, sha)
);

CREATE TABLE commit_file_stat (
    repo_id     bigint  NOT NULL,
    sha         text    NOT NULL,
    path        text    NOT NULL,
    old_path    text    NOT NULL DEFAULT '',
    change_type text    NOT NULL,
    added       bigint  NOT NULL DEFAULT 0,
    removed     bigint  NOT NULL DEFAULT 0,
    is_binary   boolean NOT NULL DEFAULT false,
    PRIMARY KEY (repo_id, sha, path),
    FOREIGN KEY (repo_id, sha) REFERENCES commit_stat (repo_id, sha) ON DELETE CASCADE
);

-- Qualifying-PR LOC: integrated before/after trees, kept separate from commit LOC (different diff policy).
CREATE TABLE pr_loc (
    pull_request_id bigint      PRIMARY KEY REFERENCES pull_request (id) ON DELETE CASCADE,
    status          text        NOT NULL CHECK (status IN ('MEASURED','UNAVAILABLE','AMBIGUOUS','ERROR')),
    base_sha        text        NOT NULL DEFAULT '',
    head_sha        text        NOT NULL DEFAULT '',
    method          text        NOT NULL DEFAULT '',   -- e.g. 'merge-commit:first-parent', 'squash:parent', 'rebase:ancestor'
    added           bigint,
    removed         bigint,
    file_count      int,
    diff_config     text        NOT NULL,
    source          text        NOT NULL DEFAULT 'git-numstat',
    reason          text        NOT NULL DEFAULT '',
    measured_at     timestamptz NOT NULL
);

CREATE TABLE pr_file_stat (
    pull_request_id bigint  NOT NULL REFERENCES pr_loc (pull_request_id) ON DELETE CASCADE,
    path            text    NOT NULL,
    old_path        text    NOT NULL DEFAULT '',
    change_type     text    NOT NULL,
    added           bigint  NOT NULL DEFAULT 0,
    removed         bigint  NOT NULL DEFAULT 0,
    is_binary       boolean NOT NULL DEFAULT false,
    PRIMARY KEY (pull_request_id, path)
);

-- ---------------------------------------------------------------- JIRA
CREATE TABLE jira_project (
    site          text        NOT NULL,
    project_id    text        NOT NULL,
    key           text        NOT NULL,
    name          text        NOT NULL DEFAULT '',
    type_key      text        NOT NULL DEFAULT '',
    style         text        NOT NULL DEFAULT '',
    status        text        NOT NULL DEFAULT 'ACTIVE' CHECK (status IN ('ACTIVE','INACCESSIBLE')),
    first_seen_at timestamptz NOT NULL,
    last_seen_at  timestamptz NOT NULL,
    backfill_cutoff timestamptz,                  -- cutoff of the inception backfill that covered this project (NULL = still owed)
    PRIMARY KEY (site, project_id)
);
CREATE TABLE jira_project_key (
    site          text        NOT NULL,
    project_id    text        NOT NULL,
    key           text        NOT NULL,
    first_seen_at timestamptz NOT NULL,
    last_seen_at  timestamptz NOT NULL,
    PRIMARY KEY (site, project_id, key)
);

CREATE TABLE jira_status (
    site             text        NOT NULL,
    status_id        text        NOT NULL,
    name             text        NOT NULL,
    category_key     text        NOT NULL DEFAULT '',
    scope_project_id text        NOT NULL DEFAULT '',
    observed_at      timestamptz NOT NULL,
    PRIMARY KEY (site, status_id)
);
CREATE TABLE jira_resolution (
    site          text        NOT NULL,
    resolution_id text        NOT NULL,
    name          text        NOT NULL,
    observed_at   timestamptz NOT NULL,
    PRIMARY KEY (site, resolution_id)
);
-- Statuses observed per project (from issues, changelogs and project metadata) → drives "unseen status" flags.
CREATE TABLE jira_project_status (
    site          text        NOT NULL,
    project_id    text        NOT NULL,
    status_id     text        NOT NULL,
    origin        text        NOT NULL,   -- 'workflow' | 'issue' | 'changelog'
    first_seen_at timestamptz NOT NULL,
    PRIMARY KEY (site, project_id, status_id)
);

-- Timer/status classification per project: versioned, PROPOSED until an operator approves.
CREATE TABLE jira_status_config (
    id                      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    site                    text        NOT NULL,
    project_id              text        NOT NULL,
    version                 int         NOT NULL,
    state                   text        NOT NULL CHECK (state IN ('PROPOSED','APPROVED','SUPERSEDED')),
    pausing_status_ids      text[]      NOT NULL DEFAULT '{}',
    terminal_status_ids     text[]      NOT NULL DEFAULT '{}',
    excluded_status_ids     text[]      NOT NULL DEFAULT '{}',  -- local equivalents of Duplicate / Not a Bug / Cancelled …
    excluded_resolution_ids text[]      NOT NULL DEFAULT '{}',
    origin                  text        NOT NULL,               -- 'heuristic' | 'config' | 'operator'
    approved_by             text,
    approved_at             timestamptz,
    created_at              timestamptz NOT NULL DEFAULT now(),
    UNIQUE (site, project_id, version)
);

CREATE TABLE jira_issue (
    site              text        NOT NULL,
    issue_id          text        NOT NULL,          -- stable within the instance
    key               text        NOT NULL,
    project_id        text        NOT NULL,
    issue_type_id     text        NOT NULL DEFAULT '',
    issue_type_name   text        NOT NULL DEFAULT '',
    is_bug            boolean     NOT NULL,
    status_id         text        NOT NULL DEFAULT '',
    status_name       text        NOT NULL DEFAULT '',
    status_category   text        NOT NULL DEFAULT '',
    resolution_id     text        NOT NULL DEFAULT '',
    resolution_name   text        NOT NULL DEFAULT '',
    resolution_at     timestamptz,
    created_at        timestamptz NOT NULL,
    source_updated_at timestamptz NOT NULL,
    priority_id       text        NOT NULL DEFAULT '',
    priority_name     text        NOT NULL DEFAULT '',
    labels            text[],                         -- NULL = labels unknown
    module_ids        text[],                         -- NULL = module field absent/unknown; '{}' = present and empty
    assignee_id       text        NOT NULL DEFAULT '',
    history_status    text        NOT NULL DEFAULT 'MISSING' CHECK (history_status IN ('COMPLETE','TRUNCATED','MISSING')),
    in_scope          boolean     NOT NULL DEFAULT true,   -- false once it left the configured search (type change, deletion, access loss)
    scope_note        text        NOT NULL DEFAULT '',
    scopes            text[]      NOT NULL DEFAULT '{}',   -- configured scope keys that returned this issue
    observed_at       timestamptz NOT NULL,
    PRIMARY KEY (site, issue_id)
);
CREATE INDEX jira_issue_project_idx ON jira_issue (site, project_id, is_bug);
CREATE INDEX jira_issue_updated_idx ON jira_issue (site, source_updated_at);
CREATE INDEX jira_issue_key_idx ON jira_issue (site, key);

CREATE TABLE jira_issue_key (
    site          text        NOT NULL,
    issue_id      text        NOT NULL,
    key           text        NOT NULL,
    first_seen_at timestamptz NOT NULL,
    last_seen_at  timestamptz NOT NULL,
    PRIMARY KEY (site, issue_id, key)
);

-- Display names of select-list options seen on issues (module names, automation values).
CREATE TABLE jira_option (
    site        text        NOT NULL,
    field_id    text        NOT NULL,
    option_id   text        NOT NULL,
    value       text        NOT NULL,
    observed_at timestamptz NOT NULL,
    PRIMARY KEY (site, field_id, option_id)
);

-- Changelog items for the fields the metrics need (status, assignee, resolution, project, Key, issuetype, labels, module).
CREATE TABLE jira_change (
    site         text        NOT NULL,
    issue_id     text        NOT NULL,
    changelog_id text        NOT NULL,
    item_seq     int         NOT NULL,
    at           timestamptz NOT NULL,
    field        text        NOT NULL,
    from_value   text        NOT NULL DEFAULT '',
    to_value     text        NOT NULL DEFAULT '',
    from_string  text        NOT NULL DEFAULT '',
    to_string    text        NOT NULL DEFAULT '',
    PRIMARY KEY (site, issue_id, changelog_id, item_seq),
    FOREIGN KEY (site, issue_id) REFERENCES jira_issue (site, issue_id) ON DELETE CASCADE
);
CREATE INDEX jira_change_field_idx ON jira_change (site, issue_id, field, at);

-- ---------------------------------------------------------------- QA inventory (snapshot-based)
CREATE TABLE qa_test_case (
    site                 text        NOT NULL,
    issue_id             text        NOT NULL,
    key                  text        NOT NULL,
    project_id           text        NOT NULL,
    status_id            text        NOT NULL DEFAULT '',
    status_name          text        NOT NULL DEFAULT '',
    module_ids           text[],
    automation_field_id  text        NOT NULL DEFAULT '',
    automation_option_id text        NOT NULL DEFAULT '',   -- '' = unset
    automation_raw       text        NOT NULL DEFAULT '',
    created_at           timestamptz NOT NULL,
    source_updated_at    timestamptz NOT NULL,
    in_scope             boolean     NOT NULL DEFAULT true,
    first_observed_at    timestamptz NOT NULL,
    observed_at          timestamptz NOT NULL,
    PRIMARY KEY (site, issue_id)
);
-- Dated observations: a row is added whenever the classification-relevant state changes.
CREATE TABLE qa_test_case_obs (
    site                 text        NOT NULL,
    issue_id             text        NOT NULL,
    observed_at          timestamptz NOT NULL,
    state_hash           text        NOT NULL,
    status_id            text        NOT NULL DEFAULT '',
    module_ids           text[],
    automation_option_id text        NOT NULL DEFAULT '',
    automation_raw       text        NOT NULL DEFAULT '',
    in_scope             boolean     NOT NULL DEFAULT true,
    PRIMARY KEY (site, issue_id, observed_at),
    FOREIGN KEY (site, issue_id) REFERENCES qa_test_case (site, issue_id) ON DELETE CASCADE
);

-- ---------------------------------------------------------------- teams and scope mappings
CREATE TABLE team (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    key             text NOT NULL UNIQUE,
    name            text NOT NULL,
    lead_object_id  text,                 -- Entra object id of the lead (stable); NULL until verified
    lead_hint       text NOT NULL DEFAULT '',
    provenance      text NOT NULL DEFAULT ''
);
CREATE TABLE team_scope (
    id             bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    team_id        bigint      NOT NULL REFERENCES team (id) ON DELETE CASCADE,
    kind           text        NOT NULL CHECK (kind IN ('jira_module','qa_module','jira_project')),
    site           text        NOT NULL,
    external_id    text        NOT NULL,   -- module option id / project id (stable ids, not names)
    effective_from timestamptz NOT NULL DEFAULT '-infinity',
    effective_to   timestamptz,
    provenance     text        NOT NULL DEFAULT '',
    UNIQUE (team_id, kind, site, external_id, effective_from)
);

-- ---------------------------------------------------------------- SonarQube
CREATE TABLE sonar_project_map (
    source         text        NOT NULL,
    project_key    text        NOT NULL,
    branch         text        NOT NULL DEFAULT '',
    repo_id        bigint      NOT NULL REFERENCES repo (id),
    effective_from timestamptz NOT NULL DEFAULT '-infinity',
    effective_to   timestamptz,
    provenance     text        NOT NULL DEFAULT '',
    PRIMARY KEY (source, project_key, branch, effective_from)
);
CREATE TABLE sonar_analysis (
    source           text        NOT NULL,
    project_key      text        NOT NULL,
    branch           text        NOT NULL DEFAULT '',
    analysis_id      text        NOT NULL,
    analysed_at      timestamptz NOT NULL,
    revision         text        NOT NULL DEFAULT '',
    coverage_pct     numeric(7,3),
    lines_to_cover   bigint,
    uncovered_lines  bigint,
    tests            bigint,
    test_failures    bigint,
    test_errors      bigint,
    test_success_pct numeric(7,3),
    observed_at      timestamptz NOT NULL,
    PRIMARY KEY (source, project_key, branch, analysis_id)
);
CREATE INDEX sonar_analysis_time_idx ON sonar_analysis (source, project_key, branch, analysed_at DESC);

-- ---------------------------------------------------------------- security
-- Lifecycle findings from an approved feed (branch inventory). Secret findings keep metadata only.
CREATE TABLE security_feed (
    source       text        NOT NULL,
    scope_key    text        NOT NULL,              -- e.g. repo:<id> or 'org'
    categories   text[]      NOT NULL,              -- 'sast','dependency','secret'
    observed_at  timestamptz NOT NULL,
    complete     boolean     NOT NULL,
    finding_count int        NOT NULL,
    PRIMARY KEY (source, scope_key, observed_at)
);
CREATE TABLE security_finding (
    source            text        NOT NULL,
    finding_id        text        NOT NULL,
    repo_id           bigint      REFERENCES repo (id),
    category          text        NOT NULL CHECK (category IN ('sast','dependency','secret')),
    severity          text        NOT NULL CHECK (severity IN ('critical','high','medium','low','info','unknown')),
    status            text        NOT NULL CHECK (status IN ('open','fixed','mitigated','dismissed')),
    detected_at       timestamptz,
    fixed_at          timestamptz,
    first_observed_at timestamptz NOT NULL,
    last_observed_at  timestamptz NOT NULL,
    metadata          jsonb       NOT NULL DEFAULT '{}',
    PRIMARY KEY (source, finding_id)
);
CREATE INDEX security_finding_repo_idx ON security_finding (repo_id, category, status);

-- CI scan evidence (Veracode Pipeline Scan artifacts published by Azure Pipelines).
CREATE TABLE ci_scan (
    id               bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    source           text        NOT NULL,           -- 'veracode-pipeline-scan'
    repo_id          bigint      NOT NULL REFERENCES repo (id),
    build_id         bigint      NOT NULL,
    definition_id    int         NOT NULL,
    definition_name  text        NOT NULL DEFAULT '',
    reason           text        NOT NULL DEFAULT '',
    pr_number        bigint,
    source_branch    text        NOT NULL DEFAULT '',
    scanned_sha      text        NOT NULL,            -- build sourceVersion (merge commit for PR runs)
    parent_shas      text[]      NOT NULL DEFAULT '{}', -- parents of scanned_sha: [target, source head] for PR merge builds
    target_ref       text        NOT NULL DEFAULT '',
    build_result     text        NOT NULL DEFAULT '',  -- policy gate outcome, separate from scan completion
    scan_status      text        NOT NULL DEFAULT '',  -- from the scan result itself
    scan_complete    boolean     NOT NULL,
    scan_id          text        NOT NULL DEFAULT '',
    scan_type        text        NOT NULL DEFAULT '',
    engine_version   text        NOT NULL DEFAULT '',
    modules          jsonb       NOT NULL DEFAULT '[]',
    config_sig       text        NOT NULL DEFAULT '',  -- comparable rules/filters/modules signature
    finished_at      timestamptz,
    artifact_name    text        NOT NULL DEFAULT '',
    artifact_hash    text        NOT NULL DEFAULT '',
    finding_count    int,
    policy_filtered_count int,
    baseline_artifact_hash text  NOT NULL DEFAULT '',  -- native baseline provenance, when traceable
    baseline_sha     text        NOT NULL DEFAULT '',
    native_new_count int,
    evidence_status  text        NOT NULL CHECK (evidence_status IN ('OK','NO_ARTIFACT','INCOMPLETE_SCAN','UNPARSEABLE','EXPIRED')),
    evidence_note    text        NOT NULL DEFAULT '',
    observed_at      timestamptz NOT NULL,
    UNIQUE (source, repo_id, build_id)
);
CREATE INDEX ci_scan_sha_idx ON ci_scan (repo_id, scanned_sha);
CREATE INDEX ci_scan_pr_idx ON ci_scan (repo_id, pr_number);

CREATE TABLE ci_scan_finding (
    ci_scan_id  bigint NOT NULL REFERENCES ci_scan (id) ON DELETE CASCADE,
    fingerprint text   NOT NULL,     -- cross-scan identity (flaw_match tuple + CWE), never the scan-local issue id
    ordinal     int    NOT NULL DEFAULT 0,
    severity    int    NOT NULL,
    cwe_id      text   NOT NULL DEFAULT '',
    native_new  boolean,             -- result of the scan's own baseline comparison; NULL = none was run
    PRIMARY KEY (ci_scan_id, fingerprint, ordinal)
);
