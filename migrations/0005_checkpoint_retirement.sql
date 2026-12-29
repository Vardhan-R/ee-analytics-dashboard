-- 0005: a checkpoint whose scope no longer exists (repository deleted, disabled or excluded by configuration,
--       JIRA search removed from the configuration, seed project no longer visible) is marked as retired by the
--       discovery step instead of being judged "stale" forever. The row is kept: when the scope comes back, the
--       next sync continues from its high-water mark and clears the marker.
-- Forward-only and non-destructive: existing rows keep their data and start as live.

ALTER TABLE checkpoint ADD COLUMN retired_at timestamptz;
ALTER TABLE checkpoint ADD COLUMN retired_reason text NOT NULL DEFAULT '';
