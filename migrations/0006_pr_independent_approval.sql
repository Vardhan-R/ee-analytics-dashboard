-- 0006: whether a pull request was approved by at least one human other than its creator. Completed / merged
--       counts and cycle times only include pull requests with such an approval.
-- Forward-only and non-destructive: rows of earlier metric runs keep their meaning (computed without the rule).

ALTER TABLE m_pr ADD COLUMN independent_approval boolean NOT NULL DEFAULT true;
