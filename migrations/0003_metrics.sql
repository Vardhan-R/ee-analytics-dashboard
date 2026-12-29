-- 0003_metrics: layer 3, derived facts. Written only by `recompute` (or the metrics stage of a run),
-- one metric_run at a time, inside a single transaction that also flips the PUBLISHED pointer.
-- Roll-ups (subtree, month, repository, initiative) are computed from these facts on demand, so every
-- displayed number is reproducible offline from this layer plus the pinned organisation snapshot.

CREATE TABLE metric_run (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    version         text        NOT NULL,           -- metric definition version
    config_hash     text        NOT NULL,           -- hash of the metric-relevant configuration
    cutoff          timestamptz NOT NULL,           -- reporting cutoff (UTC instant)
    org_snapshot_id bigint      REFERENCES org_snapshot (id),
    include_root    boolean     NOT NULL DEFAULT false,
    status          text        NOT NULL CHECK (status IN ('BUILDING','PUBLISHED','SUPERSEDED','FAILED')),
    trigger         text        NOT NULL DEFAULT '',  -- 'recompute' | 'run:<id>'
    started_at      timestamptz NOT NULL DEFAULT now(),
    published_at    timestamptz,
    input_digest    text        NOT NULL DEFAULT '',  -- digest of the normalised inputs that were read
    output_digest   text        NOT NULL DEFAULT '',  -- digest of the derived facts (identical inputs ⇒ identical digest)
    context         jsonb       NOT NULL DEFAULT '{}' -- small dimensions frozen with the run: repos, refs, teams, coverage, policies
);
CREATE UNIQUE INDEX metric_run_published_idx ON metric_run ((1)) WHERE status = 'PUBLISHED';

-- How every source identity was classified for this run (never by display name).
CREATE TABLE m_actor (
    run_id      bigint  NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    identity_id bigint  NOT NULL,
    actor_key   text    NOT NULL,   -- 'p:<person id>' | 'e:<entra object id>' | 'u:<source>:<external id>'
    class       text    NOT NULL CHECK (class IN ('SUBTREE','OUTSIDE','UNMATCHED','AMBIGUOUS','BOT','GROUP')),
    person_id   bigint,
    method      text    NOT NULL,   -- 'entra_object_id' | 'email' | 'upn' | 'manual' | 'ado_link' | 'bot_rule:<name>' | 'none'
    label       text    NOT NULL DEFAULT '',
    candidates  bigint[],           -- people an AMBIGUOUS identity could belong to (their coverage is flagged)
    PRIMARY KEY (run_id, identity_id)
);
CREATE INDEX m_actor_key_idx ON m_actor (run_id, actor_key);

-- One row per repository/SHA on the default ref at or before the cutoff.
CREATE TABLE m_commit (
    run_id       bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    repo_id      bigint      NOT NULL,
    sha          text        NOT NULL,
    identity_id  bigint,
    actor_key    text        NOT NULL,
    class        text        NOT NULL,
    person_id    bigint,
    authored_at  timestamptz NOT NULL,
    month        date        NOT NULL,             -- UTC month of the author time
    counted      boolean     NOT NULL,             -- human, non-merge commit ⇒ contributes to commit volume
    skip_reason  text        NOT NULL DEFAULT '',  -- 'merge' | 'bot' | ''
    loc_status   text        NOT NULL CHECK (loc_status IN ('MEASURED','OVERSIZE','UNAVAILABLE','NOT_COUNTED')),
    added        bigint,                           -- filtered lines (NULL unless MEASURED)
    removed      bigint,
    raw_added    bigint,                           -- before path exclusions (threshold basis)
    raw_removed  bigint,
    exclusions   jsonb       NOT NULL DEFAULT '{}', -- {reason: {files, added, removed}}
    PRIMARY KEY (run_id, repo_id, sha)
);
CREATE INDEX m_commit_person_idx ON m_commit (run_id, person_id, month);

-- One row per pull request observed at or before the cutoff (all targets, all statuses).
CREATE TABLE m_pr (
    run_id            bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    pull_request_id   bigint      NOT NULL,
    repo_id           bigint      NOT NULL,
    pr_number         bigint      NOT NULL,
    identity_id       bigint,
    actor_key         text        NOT NULL,
    class             text        NOT NULL,
    person_id         bigint,
    status            text        NOT NULL,          -- status as of cutoff
    created_at        timestamptz NOT NULL,
    closed_at         timestamptz,
    open_month        date        NOT NULL,
    close_month       date,
    target_ref        text        NOT NULL,
    completed         boolean     NOT NULL,
    cycle_seconds     bigint,
    -- report measures (default ref)
    merged            boolean     NOT NULL,
    merge_evidence    text        NOT NULL,
    reviewed_revisions int,                          -- NULL = feedback history unavailable
    revision_status   text        NOT NULL,          -- 'COMPLETE' | 'INCOMPLETE:<reason>' | 'NOT_COMPLETED'
    -- qualifying-PR measures (contribution branch)
    qualifying        boolean     NOT NULL,
    qualify_note      text        NOT NULL DEFAULT '',
    contribution_ref  text        NOT NULL DEFAULT '',
    loc_status        text        NOT NULL DEFAULT 'NOT_APPLICABLE',
    loc_added         bigint,
    loc_removed       bigint,
    loc_files         int,
    review_status     text        NOT NULL DEFAULT 'NOT_APPLICABLE', -- 'COMPLETE' | 'UNAVAILABLE'
    commenters        int,                           -- |C|
    rounds_sum        int,                           -- Σ R_c
    rounds_max        int,                           -- max R_c
    material_revisions int,
    PRIMARY KEY (run_id, pull_request_id)
);
CREATE INDEX m_pr_person_idx ON m_pr (run_id, person_id);

-- R_c per commenter on qualifying PRs, with attribution provenance.
CREATE TABLE m_pr_commenter (
    run_id          bigint  NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    pull_request_id bigint  NOT NULL,
    identity_id     bigint  NOT NULL,
    actor_key       text    NOT NULL,
    rounds          int     NOT NULL,
    threads         int     NOT NULL,
    by_context      int     NOT NULL,   -- threads attributed through iteration context
    by_time         int     NOT NULL,   -- threads attributed by publication time
    ambiguous       boolean NOT NULL DEFAULT false,
    PRIMARY KEY (run_id, pull_request_id, identity_id)
);

-- Reviewer–PR participation (non-author humans): evidence, approvals, authored comments.
CREATE TABLE m_pr_review (
    run_id          bigint  NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    pull_request_id bigint  NOT NULL,
    identity_id     bigint  NOT NULL,
    actor_key       text    NOT NULL,
    class           text    NOT NULL,
    person_id       bigint,
    approved        boolean NOT NULL,
    comments        int     NOT NULL,
    vote_events     int     NOT NULL,
    vote_source     text    NOT NULL,   -- 'events' | 'reviewer_state' | 'none'
    PRIMARY KEY (run_id, pull_request_id, identity_id)
);
CREATE INDEX m_pr_review_person_idx ON m_pr_review (run_id, person_id);

-- One row per bug (stable issue id) as of the cutoff. Never keyed or aggregated by person.
CREATE TABLE m_bug (
    run_id            bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    site              text        NOT NULL,
    issue_id          text        NOT NULL,
    key               text        NOT NULL,
    project_id        text        NOT NULL,
    created_at        timestamptz NOT NULL,
    state             text        NOT NULL CHECK (state IN ('RESOLVED','ONGOING')),
    resolved_at       timestamptz,                    -- effective resolution instant as of cutoff
    eligible          boolean     NOT NULL,
    exclusion         text        NOT NULL DEFAULT '', -- 'resolution:<id>' | 'status:<id>'
    duration_status   text        NOT NULL CHECK (duration_status IN ('COMPLETE','INCOMPLETE')),
    incomplete_reason text        NOT NULL DEFAULT '',
    running_seconds   bigint,                          -- development-side time (non-pausing statuses)
    elapsed_seconds   bigint,                          -- creation → resolution (or cutoff)
    reopen_count      int,                             -- NULL = unknown (history incomplete)
    qa_detected       boolean,                         -- NULL = labels unknown
    module_ids        text[],                          -- NULL = field unknown/absent
    priority_name     text        NOT NULL DEFAULT '',
    status_id         text        NOT NULL DEFAULT '',
    status_name       text        NOT NULL DEFAULT '',
    config_version    int,
    PRIMARY KEY (run_id, site, issue_id)
);
CREATE INDEX m_bug_project_idx ON m_bug (run_id, site, project_id);

CREATE TABLE m_test_case (
    run_id      bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    site        text        NOT NULL,
    issue_id    text        NOT NULL,
    key         text        NOT NULL,
    module_ids  text[],
    active      boolean     NOT NULL,
    class       text        NOT NULL CHECK (class IN ('U','A','P','N','UNSET','UNMAPPED')),
    observed_at timestamptz NOT NULL,
    PRIMARY KEY (run_id, site, issue_id)
);

CREATE TABLE m_analysis (
    run_id       bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    repo_id      bigint      NOT NULL,
    source       text        NOT NULL,
    project_key  text        NOT NULL,
    branch       text        NOT NULL,
    analysis_id  text        NOT NULL,
    analysed_at  timestamptz NOT NULL,
    coverage_pct double precision,
    tests        bigint,
    pass_pct     double precision,
    lines_to_cover bigint,
    uncovered_lines bigint,
    test_failures bigint,
    test_errors  bigint,
    PRIMARY KEY (run_id, repo_id, source, project_key, branch, analysis_id)
);

CREATE TABLE m_finding (
    run_id      bigint      NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    source      text        NOT NULL,
    finding_id  text        NOT NULL,
    repo_id     bigint,
    category    text        NOT NULL,
    severity    text        NOT NULL,
    status      text        NOT NULL,
    detected_at timestamptz,
    fixed_at    timestamptz,
    PRIMARY KEY (run_id, source, finding_id)
);

-- New Veracode findings on a qualifying PR relative to its target baseline (one comparison per PR).
CREATE TABLE m_pr_scan (
    run_id          bigint  NOT NULL REFERENCES metric_run (id) ON DELETE CASCADE,
    pull_request_id bigint  NOT NULL,
    status          text    NOT NULL CHECK (status IN ('COMPARED','NA')),
    reason          text    NOT NULL DEFAULT '',
    method          text    NOT NULL DEFAULT '',     -- 'native_baseline' | 'fingerprint'
    subset          text    NOT NULL DEFAULT '',     -- 'all findings' | 'policy-filtered'
    pr_scan_id      bigint,
    baseline_scan_id bigint,
    pr_scan_sha     text    NOT NULL DEFAULT '',
    baseline_sha    text    NOT NULL DEFAULT '',
    new_total       int,
    new_by_severity jsonb   NOT NULL DEFAULT '{}',
    PRIMARY KEY (run_id, pull_request_id)
);
