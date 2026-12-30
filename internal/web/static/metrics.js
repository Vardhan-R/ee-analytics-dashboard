// Measures shared by the detailed view (/classic) and the minimal view (/): how each one is read from an
// aggregate of the API, its unit and number kind, and a short explanation with a link to its definition on
// the methodology page (shown behind the "?" next to the measure's name).

import { count, na, restricted } from './lib.js';

export const NO_LOC = 'no commit in this selection has line statistics';

/** Commit LOC totals are unknown, not zero, when no commit of the selection has line statistics. */
export function loc(a, value) {
  if (a.commits > 0 && a.loc_measured === 0) return na(NO_LOC);
  return { v: value, n: a.loc_measured };
}

export const PM = 'active person-months';

/** A derived rate of an aggregate; rows without figures (withheld or absent) yield N/A instead of failing. */
export function rate(a, key) {
  return (a && a.rates && a.rates[key]) || na('not available');
}

// group: the personal metric group a measure belongs to (commits | prs | reviews), or bugs.
export const METRICS = [
  { key: 'commits', group: 'commits', label: 'Commits', unit: 'commits', kind: 'int', get: (a) => count(a.commits) },
  { key: 'commit_people', group: 'commits', label: 'People committing', unit: 'people', kind: 'int', get: (a) => count(a.commit_people) },
  { key: 'commits_per_pm', group: 'commits', label: 'Commits per active person', unit: 'commits per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'commits_per_pm') },
  { key: 'added', group: 'commits', label: 'LOC added', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.added) },
  { key: 'removed', group: 'commits', label: 'LOC removed', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.removed) },
  { key: 'net', group: 'commits', label: 'Net LOC (added − removed)', unit: 'lines', kind: 'int', den: 'commits with line statistics', get: (a) => loc(a, a.added - a.removed) },
  { key: 'added_per_pm', group: 'commits', label: 'LOC added per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'added_per_pm') },
  { key: 'removed_per_pm', group: 'commits', label: 'LOC removed per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'removed_per_pm') },
  { key: 'net_per_pm', group: 'commits', label: 'Net LOC per active person-month', unit: 'lines per active person-month', kind: 'rate', den: PM, get: (a) => rate(a, 'net_per_pm') },
  { key: 'prs_authored', group: 'prs', label: 'PRs authored', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_authored) },
  { key: 'prs_completed', group: 'prs', label: 'PRs completed', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_completed) },
  { key: 'prs_merged', group: 'prs', label: 'PRs merged into the contribution branch', unit: 'PRs', kind: 'int', get: (a) => count(a.prs_merged) },
  { key: 'revisions_per_pr', group: 'prs', label: 'Revisions per reviewed PR', unit: 'revisions per reviewed PR', kind: 'rate', den: 'reviewed PRs', get: (a) => rate(a, 'revisions_per_pr') },
  { key: 'one_revision_pct', group: 'prs', label: 'One-revision share', unit: '% of reviewed PRs', kind: 'pct', den: 'reviewed PRs', get: (a) => rate(a, 'one_revision_pct') },
  { key: 'cycle_median_seconds', group: 'prs', label: 'Median PR cycle time', unit: 'time from creation to completion', kind: 'duration', den: 'completed PRs', get: (a) => rate(a, 'cycle_median_seconds') },
  { key: 'participations', group: 'reviews', label: 'Review participations', unit: 'reviewer–PR participations', kind: 'int', get: (a) => count(a.participations) },
  { key: 'approvals', group: 'reviews', label: 'Approvals given', unit: 'PRs approved', kind: 'int', get: (a) => count(a.approvals) },
  { key: 'comments', group: 'reviews', label: 'Review comments written', unit: 'comments', kind: 'int', get: (a) => count(a.comments) },
  { key: 'bugs_raised', group: 'bugs', label: 'Bugs raised', unit: 'bugs', kind: 'int', bug: 'bugs_raised' },
  { key: 'bugs_resolved', group: 'bugs', label: 'Bugs resolved', unit: 'bugs', kind: 'int', bug: 'bugs_resolved' },
];

export const METRIC_GROUPS = [
  ['commits', 'Commits and commit LOC'],
  ['prs', 'Pull requests'],
  ['reviews', 'Review participation'],
  ['bugs', 'Bugs (mapped teams)'],
];

const BUG_SCOPE = 'bugs are counted for mapped teams and initiatives, not per person or report';

/** Value of a measure for a month point or a team row. */
export function metricValue(metric, row) {
  if (isRestricted(row)) return restricted();
  if (metric.bug) return row[metric.bug] === undefined ? na(BUG_SCOPE) : count(row[metric.bug]);
  return metric.get(row);
}

/** Personal metric group states; a team (subtree) view shows every group. */
export function groupStates(scope) {
  const gs = { commits: 'visible', prs: 'visible', reviews: 'visible', info: {} };
  if (scope.mode !== 'self') return gs;
  for (const g of scope.groups || []) {
    gs[g.key] = g.state;
    gs.info[g.key] = g;
  }
  return gs;
}

export function availableMetrics(scope, gs) {
  const hasBugs = scope.mode !== 'self' && (scope.monthly || []).some((m) => m.bugs_raised !== undefined);
  return METRICS.filter((m) => (m.group === 'bugs' ? hasBugs : gs[m.group] === 'visible'));
}

/**
 * Months, repositories and team rows the API withheld from this role: a month or repository carries
 * restricted: true, a team row state "restricted"; none of them has usable figures.
 */
export function isRestricted(row) {
  return Boolean(row) && (row.restricted === true || row.state === 'restricted');
}

// ---------------------------------------------------------------- short explanations

const M = (anchor) => `/methodology#${anchor}`;

/** key → [one or two sentences, methodology link]. Wording follows the methodology page, shortened. */
export const HELP = {
  commits: ['Human, non-merge commits on each repository’s contribution branch, in the UTC month of the author time. Merge commits and bots are excluded.', M('m-commits')],
  commit_people: ['Distinct people with at least one counted commit in the selection.', M('m-commit-people')],
  commits_per_pm: ['Commits divided by active person-months: one person with a commit in one month is one person-month.', M('m-commits-per-pm')],
  added: ['Text lines added by counted commits, measured with Git against each commit’s parent. Binary, lockfile, generated and vendored files and commits over 50,000 lines are excluded.', M('m-loc')],
  removed: ['Text lines removed by counted commits, measured with Git against each commit’s parent. Same file exclusions as LOC added.', M('m-loc')],
  net: ['LOC added minus LOC removed by counted commits; negative values are kept.', M('m-loc')],
  added_per_pm: ['LOC added divided by active person-months (people with a commit, counted once per month).', M('m-loc-per-pm')],
  removed_per_pm: ['LOC removed divided by active person-months (people with a commit, counted once per month).', M('m-loc-per-pm')],
  net_per_pm: ['Net commit LOC (added − removed) divided by active person-months: one person with a commit in one month is one person-month.', M('m-loc-per-pm')],
  prs_authored: ['Pull requests opened, any target branch or status, counted in the month they were opened.', M('m-prs-authored')],
  prs_completed: ['Pull requests completed into any branch, counted in the completion month. Not the same as merged.', M('m-prs-completed')],
  prs_merged: ['Completed PRs that target the repository’s contribution branch and whose merge commit is verified on it.', M('m-prs-merged')],
  revisions_per_pr: ['Pushed revisions that received a comment or vote from someone other than the author, per reviewed completed PR.', M('m-revisions')],
  one_revision_pct: ['Share of reviewed completed PRs that needed exactly one reviewed revision.', M('m-one-revision')],
  cycle_median_seconds: ['Median calendar time from PR creation to completion, over completed PRs. Includes waiting, weekends and holidays.', M('m-cycle')],
  participations: ['Distinct reviewer–PR pairs with a comment or vote by someone other than the PR author, counted in the month the PR was opened.', M('m-participations')],
  approvals: ['Reviewer–PR pairs with an approving vote (“approved” or “approved with suggestions”).', M('m-approvals')],
  comments: ['Comments written by reviewers on other people’s PRs, replies included. Bots and the author’s own comments are not counted.', M('m-comments')],
  bugs_raised: ['Eligible bugs created in the month, for mapped teams and initiatives; bugs are never attributed to a person.', M('m-bug-flow')],
  bugs_resolved: ['Eligible bugs effectively resolved in the month, for mapped teams and initiatives; bugs are never attributed to a person.', M('m-bug-flow')],
  // Bugs by initiative (initiatives and quality view).
  raw: ['Every bug of the set, each once by its stable id, whatever its status or resolution.', M('m-bug-sets')],
  eligible_resolved: ['Resolved bugs that were not closed as duplicate, cancelled, won’t fix, not a bug or a local equivalent.', M('m-bug-sets')],
  eligible_unresolved: ['Unresolved bugs that count towards durations and open totals (not excluded by resolution or status).', M('m-bug-sets')],
  excluded: ['Bugs closed as duplicate, cancelled, won’t fix, not a bug or a local equivalent. They count in no duration.', M('m-bug-sets')],
  incomplete: ['Eligible bugs whose duration cannot be trusted, for example a status not covered by the approved status mapping.', M('m-bug-sets')],
  open_at_cutoff: ['Eligible bugs still unresolved at the cutoff, including bugs created before the selected period.', M('m-bug-flow')],
  resolved_mean_running_seconds: ['Average time that bugs resolved in the period spent in running (development-side) statuses. Paused statuses, such as QA review, are not counted.', M('m-bug-running')],
  ongoing_mean_running_seconds: ['The same running-time timer, accrued up to the cutoff, averaged over eligible bugs that are still open.', M('m-bug-ongoing')],
  median_elapsed_seconds: ['Median calendar time from creation to resolution of bugs resolved in the period, paused statuses included.', M('m-bug-elapsed')],
  raised: ['Eligible bugs created in the selected period.', M('m-bug-flow')],
  resolved: ['Eligible bugs effectively resolved in the selected period.', M('m-bug-flow')],
  reopened: ['Eligible bugs that left a resolved status at least once, out of those with a complete history.', M('m-bug-reopened')],
  qa_detected: ['Eligible bugs carrying the configured QA-detection label, out of those whose labels are known.', M('m-bug-qa')],
};

/** {text, href} for a measure key, or null. */
export function helpFor(key) {
  const entry = HELP[key];
  return entry ? { text: entry[0], href: entry[1] } : null;
}
