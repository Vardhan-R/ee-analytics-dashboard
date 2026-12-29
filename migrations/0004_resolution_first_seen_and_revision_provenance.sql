-- 0004: (a) remember when a resolution was first seen, so a resolution that appears after a status mapping was
--           approved can be flagged for configuration like an unseen status;
--       (b) persist how many feedback events of a PR were placed on a revision by publication time rather than by
--           thread iteration context (attribution confidence of "reviewed revisions").
-- Forward-only and non-destructive: existing rows keep their data.

ALTER TABLE jira_resolution ADD COLUMN first_seen_at timestamptz;
UPDATE jira_resolution SET first_seen_at = observed_at WHERE first_seen_at IS NULL;
ALTER TABLE jira_resolution ALTER COLUMN first_seen_at SET NOT NULL;
ALTER TABLE jira_resolution ALTER COLUMN first_seen_at SET DEFAULT now();

ALTER TABLE m_pr ADD COLUMN revision_by_time int;
