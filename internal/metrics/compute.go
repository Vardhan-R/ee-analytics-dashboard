package metrics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"ee-analytics/internal/config"
	"ee-analytics/internal/storage"
)

// Recomputer derives layer 3 from layer 2. It needs no network access: every input is read from
// PostgreSQL inside one repeatable-read transaction, and the result is published atomically.
type Recomputer struct {
	Store *storage.Store
	Cfg   *config.Config
	Log   *slog.Logger
}

// Actor classes.
const (
	ClassSubtree   = "SUBTREE"
	ClassOutside   = "OUTSIDE"
	ClassUnmatched = "UNMATCHED"
	ClassAmbiguous = "AMBIGUOUS"
	ClassBot       = "BOT"
	ClassGroup     = "GROUP"
)

// actor is the classification of one source identity for a run.
type actor struct {
	Key, Class, Method, Label string
	PersonID                  *int64
	Candidates                []int64
}

func (a actor) human() bool { return a.Class != ClassBot && a.Class != ClassGroup }

type member struct {
	PersonID  int64
	ManagerID *int64
	Depth     int
	ObjectID  string
	Mail, UPN string
	Name      string
}

type builder struct {
	tx        pgx.Tx
	cfg       *config.Config
	runID     int64
	cutoff    time.Time
	snapshot  *int64
	members   []member
	inScope   map[int64]bool // person ids that count towards subtree totals
	byObject  map[string]int64
	byEmail   map[string][]int64
	byLocal   map[string][]int64        // normalised e-mail local part (mail or UPN) → people of the snapshot
	orgDomain map[string]bool           // e-mail domains of the snapshot's people
	actors    map[int64]actor           // identity id → classification
	onDefault map[int64]map[string]bool // repo id → SHAs on the integration branch (contribution branch, else default ref)
	intRef    map[int64]string          // repo id → integration branch (storage.IntegrationRef)
	notes     []string
	approval  int
	botName   []*regexp.Regexp
	botEmail  []*regexp.Regexp
	botIDs    map[string]bool
	policy    *LOCPolicy
	ctxDoc    Context
}

const recomputeLockKey = 0x65655f6d6574 // "ee_met"

// Recompute derives and publishes all metrics for a cutoff. Identical inputs, configuration and cutoff
// produce an identical output digest. The previous published run is superseded in the same transaction,
// so readers never observe a half-built result.
func (r *Recomputer) Recompute(ctx context.Context, cutoff time.Time, trigger string) (int64, error) {
	cutoff = cutoff.UTC()
	policy, err := NewLOCPolicy(r.Cfg.Metrics.CommitLOC)
	if err != nil {
		return 0, err
	}
	b := &builder{cfg: r.Cfg, cutoff: cutoff, policy: policy, approval: r.Cfg.Metrics.ApprovalMinVote, botIDs: map[string]bool{}}
	if b.botName, err = compilePatterns(r.Cfg.Metrics.Bots.NamePatterns); err != nil {
		return 0, err
	}
	if b.botEmail, err = compilePatterns(r.Cfg.Metrics.Bots.EmailPatterns); err != nil {
		return 0, err
	}
	for _, id := range r.Cfg.Metrics.Bots.ADOIdentityIDs {
		b.botIDs[strings.ToLower(id)] = true
	}
	started := time.Now()
	err = pgx.BeginTxFunc(ctx, r.Store.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead}, func(tx pgx.Tx) error {
		b.tx = tx
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(recomputeLockKey)); err != nil {
			return err
		}
		if err := b.loadOrg(ctx); err != nil {
			return fmt.Errorf("organisation: %w", err)
		}
		if err := tx.QueryRow(ctx, `INSERT INTO metric_run (version, config_hash, cutoff, org_snapshot_id, include_root, status, trigger)
			VALUES ($1,$2,$3,$4,$5,'BUILDING',$6) RETURNING id`, Version, r.Cfg.MetricsHash(), cutoff, b.snapshot,
			r.Cfg.Organisation.IncludeRoot, trigger).Scan(&b.runID); err != nil {
			return err
		}
		steps := []struct {
			name string
			fn   func(context.Context) error
		}{
			{"actors", b.buildActors}, {"commits", b.buildCommits}, {"pull requests", b.buildPRs}, {"bugs", b.buildBugs},
			{"test cases", b.buildTests}, {"analyses and findings", b.buildQualityFeeds}, {"PR scans", b.buildScans},
			{"context", b.buildContext},
		}
		for _, s := range steps {
			if err := s.fn(ctx); err != nil {
				return fmt.Errorf("%s: %w", s.name, err)
			}
		}
		digest, err := b.digest(ctx)
		if err != nil {
			return err
		}
		input, err := b.inputDigest(ctx)
		if err != nil {
			return err
		}
		doc, err := json.Marshal(b.ctxDoc)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metric_run SET status = 'SUPERSEDED' WHERE status = 'PUBLISHED'`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE metric_run SET status = 'PUBLISHED', published_at = now(), output_digest = $2, context = $3, input_digest = $4 WHERE id = $1`,
			b.runID, digest, doc, input); err != nil {
			return err
		}
		// Keep a bounded number of superseded runs for comparison; older fact rows cascade away.
		keep := r.Cfg.Metrics.KeepPublishedRuns
		if keep < 1 {
			keep = 1
		}
		_, err = tx.Exec(ctx, `DELETE FROM metric_run WHERE id IN (
			SELECT id FROM metric_run WHERE status IN ('SUPERSEDED','FAILED','BUILDING') AND id <> $1 ORDER BY id DESC OFFSET $2)`, b.runID, keep)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("recompute: %w", err)
	}
	if r.Log != nil {
		r.Log.Info("metrics published", "metric_run", b.runID, "version", Version, "cutoff", cutoff.Format(time.RFC3339),
			"elapsed", time.Since(started).Round(time.Millisecond).String())
	}
	return b.runID, nil
}

func compilePatterns(pats []string) ([]*regexp.Regexp, error) {
	var out []*regexp.Regexp
	for _, p := range pats {
		re, err := regexp.Compile(p)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", p, err)
		}
		out = append(out, re)
	}
	return out, nil
}

// loadOrg pins the organisation snapshot: the latest complete one at or before the cutoff, else the latest
// partial one, else (cutoff precedes all snapshots) the earliest snapshot — historical membership is only
// known from snapshots, which the run context states explicitly.
func (b *builder) loadOrg(ctx context.Context) error {
	var id int64
	var complete bool
	var takenAt time.Time
	err := b.tx.QueryRow(ctx, `SELECT id, complete, taken_at FROM org_snapshot WHERE taken_at <= $1 ORDER BY complete DESC, taken_at DESC LIMIT 1`, b.cutoff).
		Scan(&id, &complete, &takenAt)
	if errors.Is(err, pgx.ErrNoRows) {
		err = b.tx.QueryRow(ctx, `SELECT id, complete, taken_at FROM org_snapshot ORDER BY taken_at ASC LIMIT 1`).Scan(&id, &complete, &takenAt)
		if err == nil {
			b.notes = append(b.notes, "cutoff precedes the first organisation snapshot; membership as of "+takenAt.Format("2006-01-02")+" is used")
		}
	}
	b.inScope, b.byObject, b.byEmail = map[int64]bool{}, map[string]int64{}, map[string][]int64{}
	b.byLocal, b.orgDomain = map[string][]int64{}, map[string]bool{}
	if errors.Is(err, pgx.ErrNoRows) {
		b.notes = append(b.notes, "no organisation snapshot available: every contributor is unmatched")
		return nil
	}
	if err != nil {
		return err
	}
	b.snapshot = &id
	if !complete {
		b.notes = append(b.notes, "organisation snapshot is incomplete (a subtree could not be read)")
	}
	b.ctxDoc.SnapshotAt = &takenAt
	b.ctxDoc.SnapshotComplete = complete
	rows, err := b.tx.Query(ctx, `SELECT m.person_id, m.manager_person_id, m.depth, p.object_id, lower(p.mail), lower(p.upn), p.display_name
		FROM org_member m JOIN person p ON p.id = m.person_id
		WHERE m.snapshot_id = $1 AND NOT (p.display_name = ANY($2::text[])) /* organisation.hidden_display_names */
		ORDER BY m.depth, m.person_id`, id, hiddenNames(b.cfg.Organisation.HiddenDisplayNames))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var m member
		if err := rows.Scan(&m.PersonID, &m.ManagerID, &m.Depth, &m.ObjectID, &m.Mail, &m.UPN, &m.Name); err != nil {
			return err
		}
		b.members = append(b.members, m)
		b.byObject[m.ObjectID] = m.PersonID
		for _, e := range []string{m.Mail, m.UPN} {
			if local, domain, ok := splitEmail(e); ok {
				b.orgDomain[domain] = true
				if k := normLocal(local); k != "" && !containsID(b.byLocal[k], m.PersonID) {
					b.byLocal[k] = append(b.byLocal[k], m.PersonID)
				}
			}
			if e != "" && !containsID(b.byEmail[e], m.PersonID) {
				b.byEmail[e] = append(b.byEmail[e], m.PersonID)
			}
		}
		if m.Depth >= 1 || b.cfg.Organisation.IncludeRoot {
			b.inScope[m.PersonID] = true
		}
	}
	return rows.Err()
}

func containsID(list []int64, id int64) bool {
	for _, x := range list {
		if x == id {
			return true
		}
	}
	return false
}

type identityRow struct {
	ID                                            int64
	Source, Scope, External, Name, Unique, Schema string
	Entra                                         *string
	Container                                     bool
}

func (b *builder) isBot(i identityRow) (bool, string) {
	if i.Source == "ado" && b.botIDs[strings.ToLower(i.External)] {
		return true, "bot_rule:identity_id"
	}
	for _, re := range b.botName {
		if re.MatchString(i.Name) {
			return true, "bot_rule:name"
		}
	}
	email := i.Unique
	if i.Source == "git" {
		email = i.External
	}
	for _, re := range b.botEmail {
		if re.MatchString(email) {
			return true, "bot_rule:email"
		}
	}
	return false, ""
}

// person returns the classification for a directory person id.
func (b *builder) personActor(personID int64, method, label string) actor {
	if b.inScope[personID] {
		p := personID
		return actor{Key: fmt.Sprintf("p:%d", personID), Class: ClassSubtree, Method: method, Label: label, PersonID: &p}
	}
	// A snapshot member outside the totals can only be the root, excluded by the root inclusion rule.
	return actor{Key: fmt.Sprintf("r:%d", personID), Class: ClassOutside, Method: method + " (root, excluded by the root inclusion rule)", Label: label}
}

// buildActors classifies every source identity as matched in the subtree, verified outside it, unmatched,
// ambiguous, bot or group — by Entra object id, verified e-mail/UPN equality or an explicit mapping.
// Display names are never compared.
func (b *builder) buildActors(ctx context.Context) error {
	rows, err := b.tx.Query(ctx, `SELECT id, source, scope, external_id, display_name, unique_name, schema_class, entra_object_id, is_container
		FROM identity ORDER BY id`)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (identityRow, error) {
		var i identityRow
		err := r.Scan(&i.ID, &i.Source, &i.Scope, &i.External, &i.Name, &i.Unique, &i.Schema, &i.Entra, &i.Container)
		return i, err
	})
	if err != nil {
		return err
	}
	// Explicit operator mappings effective at the cutoff (latest wins).
	type manual struct {
		kind   string
		person *int64
	}
	manuals := map[int64]manual{}
	mrows, err := b.tx.Query(ctx, `SELECT identity_id, kind, person_id FROM identity_mapping
		WHERE effective_from <= $1 AND (effective_to IS NULL OR effective_to > $1) ORDER BY created_at, id`, b.cutoff)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var id int64
		var m manual
		if err := mrows.Scan(&id, &m.kind, &m.person); err != nil {
			mrows.Close()
			return err
		}
		manuals[id] = m
	}
	mrows.Close()
	// ADO identities verified by the identity service, by their e-mail-like unique name (links git e-mails).
	adoByMail := map[string]map[string]bool{}
	for _, i := range ids {
		if i.Source == "ado" && i.Entra != nil && *i.Entra != "" && i.Unique != "" {
			k := strings.ToLower(i.Unique)
			if adoByMail[k] == nil {
				adoByMail[k] = map[string]bool{}
			}
			adoByMail[k][*i.Entra] = true
		}
	}
	byMail := func(email, method, label string, fallbackKey string) actor {
		switch people := b.byEmail[strings.ToLower(email)]; len(people) {
		case 1:
			return b.personActor(people[0], method, label)
		case 0:
			return actor{Key: fallbackKey, Class: ClassUnmatched, Method: "none", Label: label}
		default:
			return actor{Key: fallbackKey, Class: ClassAmbiguous, Method: method + ": several people share this address", Label: label,
				Candidates: append([]int64(nil), people...)}
		}
	}
	b.actors = map[int64]actor{}
	out := make([][]any, 0, len(ids))
	for _, i := range ids {
		label := i.Name
		if i.Source == "git" {
			label = strings.TrimSpace(i.Name + " <" + i.External + ">")
		}
		raw := fmt.Sprintf("u:%s:%s", i.Source, i.External)
		var a actor
		m, hasManual := manuals[i.ID]
		bot, botRule := b.isBot(i)
		switch {
		case hasManual && m.kind == "BOT":
			a = actor{Key: "b:" + raw[2:], Class: ClassBot, Method: "manual", Label: label}
		case hasManual && m.kind == "PERSON" && m.person != nil:
			a = b.personActor(*m.person, "manual", label)
			if _, known := b.personInSnapshot(*m.person); !known {
				a = actor{Key: raw, Class: ClassOutside, Method: "manual (person not in the organisation snapshot)", Label: label}
			}
		case hasManual && m.kind == "EXTERNAL":
			a = actor{Key: raw, Class: ClassOutside, Method: "manual", Label: label}
		case i.Container || strings.EqualFold(i.Schema, "Group"):
			a = actor{Key: "g:" + raw[2:], Class: ClassGroup, Method: "group identity", Label: label}
		case bot:
			a = actor{Key: "b:" + raw[2:], Class: ClassBot, Method: botRule, Label: label}
		case i.Source == "ado" && i.Entra != nil && *i.Entra != "":
			if pid, ok := b.byObject[*i.Entra]; ok {
				a = b.personActor(pid, "entra_object_id", label)
			} else {
				a = actor{Key: "e:" + *i.Entra, Class: ClassOutside, Method: "entra_object_id", Label: label}
			}
		case i.Source == "ado":
			a = byMail(i.Unique, "email", label, raw)
		case i.Source == "git":
			a = byMail(i.External, "email", label, raw)
			if a.Class == ClassUnmatched {
				if entra := adoByMail[i.External]; len(entra) == 1 {
					for e := range entra {
						if pid, ok := b.byObject[e]; ok {
							a = b.personActor(pid, "ado_link", label)
						} else {
							a = actor{Key: "e:" + e, Class: ClassOutside, Method: "ado_link", Label: label}
						}
					}
				}
			}
			if a.Class == ClassUnmatched {
				if pid, method, ok := b.machineEmailMatch(i.External, i.Name); ok {
					a = b.personActor(pid, method, label)
				}
			}
		default:
			a = actor{Key: raw, Class: ClassUnmatched, Method: "none", Label: label}
		}
		b.actors[i.ID] = a
		out = append(out, []any{b.runID, i.ID, a.Key, a.Class, a.PersonID, a.Method, a.Label, a.Candidates})
	}
	_, err = b.tx.CopyFrom(ctx, pgx.Identifier{"m_actor"}, []string{"run_id", "identity_id", "actor_key", "class", "person_id", "method", "label",
		"candidates"}, pgx.CopyFromRows(out))
	return err
}

// machineEmailMatch links a git author e-mail that no directory record carries — typically one git made up from
// the login and the machine name (anupriya.singh@CTIPL-MAC-1377.local) — to a person of the snapshot. It needs
// all of: the local part equals the local part of exactly one person's mail or UPN (case, dots, hyphens and
// underscores ignored); the domain is not one of the organisation's own mail domains (such an address that did not
// match belongs to another account); and either the domain is one a machine made up (.local, .lan, .home,
// .localdomain, an IP address, no dot) or the author name equals the person's display name. Names alone never
// link identities.
func (b *builder) machineEmailMatch(email, name string) (int64, string, bool) {
	local, domain, ok := splitEmail(strings.ToLower(strings.TrimSpace(email)))
	if !ok || b.orgDomain[domain] {
		return 0, "", false
	}
	people := b.byLocal[normLocal(local)]
	if len(people) != 1 {
		return 0, "", false
	}
	if machineDomain(domain) {
		return people[0], "machine_email_local_part", true
	}
	if m, known := b.personInSnapshot(people[0]); known && normName(m.Name) != "" && normName(m.Name) == normName(name) {
		return people[0], "email_local_part_and_name", true
	}
	return 0, "", false
}

func splitEmail(email string) (local, domain string, ok bool) {
	at := strings.LastIndex(email, "@")
	if at <= 0 || at == len(email)-1 {
		return "", "", false
	}
	return email[:at], strings.ToLower(email[at+1:]), true
}

func normLocal(local string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '.', '-', '_':
			return -1
		}
		return r
	}, strings.ToLower(local))
}

func normName(name string) string {
	return strings.Join(strings.Fields(strings.ToLower(name)), " ")
}

// machineDomain reports host names a machine gives itself, which no mail system serves.
func machineDomain(domain string) bool {
	if net.ParseIP(domain) != nil || !strings.Contains(domain, ".") {
		return true
	}
	for _, suffix := range []string{".local", ".lan", ".home", ".localdomain", ".home.arpa"} {
		if strings.HasSuffix(domain, suffix) {
			return true
		}
	}
	return false
}

func (b *builder) personInSnapshot(personID int64) (member, bool) {
	for _, m := range b.members {
		if m.PersonID == personID {
			return m, true
		}
	}
	return member{}, false
}

func (b *builder) actorOf(identityID *int64) actor {
	if identityID == nil {
		return actor{Key: "u:unknown", Class: ClassUnmatched, Method: "none", Label: "unknown actor"}
	}
	if a, ok := b.actors[*identityID]; ok {
		return a
	}
	return actor{Key: fmt.Sprintf("u:identity:%d", *identityID), Class: ClassUnmatched, Method: "none"}
}

func monthOf(t time.Time) time.Time {
	t = t.UTC()
	return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
}

type repoRow struct {
	ID                                  int64
	ADOID, Name, Status, Detail, WebURL string
	DefaultRef                          *string
}

func (b *builder) repos(ctx context.Context) ([]repoRow, error) {
	rows, err := b.tx.Query(ctx, `SELECT id, ado_repo_id, name, status, status_detail, web_url, default_ref FROM repo ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (repoRow, error) {
		var x repoRow
		err := r.Scan(&x.ID, &x.ADOID, &x.Name, &x.Status, &x.Detail, &x.WebURL, &x.DefaultRef)
		return x, err
	})
}

// buildCommits derives one fact per repository/SHA on the integration branch: who, when, whether it counts as a
// human non-merge commit, and its filtered line statistics. Commit volume is independent of LOC exclusions.
func (b *builder) buildCommits(ctx context.Context) error {
	repos, err := b.repos(ctx)
	if err != nil {
		return err
	}
	b.onDefault = map[int64]map[string]bool{}
	b.intRef = map[int64]string{}
	for _, repo := range repos {
		if repo.DefaultRef == nil {
			continue
		}
		// Commits and merges are measured on the integration branch (see storage.IntegrationRef).
		intRef, err := storage.IntegrationRef(ctx, b.tx, repo.ID, *repo.DefaultRef)
		if err != nil {
			return err
		}
		b.intRef[repo.ID] = intRef
		type crow struct {
			sha     string
			parents int
			ident   *int64
			at      time.Time
			stat    string
		}
		rows, err := b.tx.Query(ctx, `
			SELECT g.sha, cardinality(g.parent_shas), g.author_identity_id, g.author_at, COALESCE(s.status, '')
			FROM commit_ref r
			JOIN git_commit g ON g.repo_id = r.repo_id AND g.sha = r.sha
			LEFT JOIN commit_stat s ON s.repo_id = r.repo_id AND s.sha = r.sha
			WHERE r.repo_id = $1 AND r.ref = $2 AND r.removed_at IS NULL
			ORDER BY g.sha`, repo.ID, intRef)
		if err != nil {
			return err
		}
		commits, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (crow, error) {
			var c crow
			err := r.Scan(&c.sha, &c.parents, &c.ident, &c.at, &c.stat)
			return c, err
		})
		if err != nil {
			return err
		}
		set := make(map[string]bool, len(commits))
		for _, c := range commits {
			set[c.sha] = true
		}
		b.onDefault[repo.ID] = set
		files := map[string][]FileLines{}
		frows, err := b.tx.Query(ctx, `
			SELECT f.sha, f.path, f.added, f.removed, f.is_binary
			FROM commit_file_stat f JOIN commit_ref r ON r.repo_id = f.repo_id AND r.sha = f.sha AND r.ref = $2 AND r.removed_at IS NULL
			WHERE f.repo_id = $1`, repo.ID, intRef)
		if err != nil {
			return err
		}
		for frows.Next() {
			var sha string
			var f FileLines
			if err := frows.Scan(&sha, &f.Path, &f.Added, &f.Removed, &f.Binary); err != nil {
				frows.Close()
				return err
			}
			files[sha] = append(files[sha], f)
		}
		frows.Close()
		if err := frows.Err(); err != nil {
			return err
		}
		out := make([][]any, 0, len(commits))
		for _, c := range commits {
			if !c.at.Before(b.cutoff) {
				continue
			}
			a := b.actorOf(c.ident)
			counted, skip := true, ""
			switch {
			case c.parents > 1:
				counted, skip = false, "merge"
			case !a.human():
				counted, skip = false, "bot"
			}
			status := "NOT_COUNTED"
			var added, removed, rawA, rawR *int64
			excl := map[string]ExclusionTotal{}
			if counted {
				switch c.stat {
				case "MEASURED":
					loc := b.policy.Filter(files[c.sha])
					ra, rr := loc.RawAdded, loc.RawRemoved
					rawA, rawR, excl = &ra, &rr, loc.Exclusions
					if loc.Oversize {
						status = "OVERSIZE"
					} else {
						status = "MEASURED"
						ad, rm := loc.Added, loc.Removed
						added, removed = &ad, &rm
					}
				default:
					status = "UNAVAILABLE"
				}
			}
			ex, err := json.Marshal(excl)
			if err != nil {
				return err
			}
			out = append(out, []any{b.runID, repo.ID, c.sha, c.ident, a.Key, a.Class, a.PersonID, c.at, monthOf(c.at), counted, skip,
				status, added, removed, rawA, rawR, ex})
		}
		if _, err := b.tx.CopyFrom(ctx, pgx.Identifier{"m_commit"}, []string{"run_id", "repo_id", "sha", "identity_id", "actor_key", "class",
			"person_id", "authored_at", "month", "counted", "skip_reason", "loc_status", "added", "removed", "raw_added", "raw_removed", "exclusions"},
			pgx.CopyFromRows(out)); err != nil {
			return fmt.Errorf("repository %s: %w", repo.Name, err)
		}
	}
	return nil
}

// inputDigest fingerprints the normalised inputs the run read (row counts and latest observation per table), so two
// runs can be told apart by "did the inputs change" as well as by "did the result change".
func (b *builder) inputDigest(ctx context.Context) (string, error) {
	var d string
	err := b.tx.QueryRow(ctx, `SELECT md5(concat_ws('|',
		(SELECT count(*)::text || ':' || COALESCE(max(observed_at)::text, '') || ':' || COALESCE(max(detail_observed_at)::text, '') FROM pull_request),
		(SELECT count(*)::text FROM pr_thread), (SELECT count(*)::text FROM pr_comment), (SELECT count(*)::text FROM pr_iteration),
		(SELECT count(*)::text FROM git_commit), (SELECT count(*)::text FROM commit_ref WHERE removed_at IS NULL),
		(SELECT count(*)::text || ':' || COALESCE(max(measured_at)::text, '') FROM commit_stat),
		(SELECT count(*)::text || ':' || COALESCE(max(measured_at)::text, '') FROM pr_loc),
		(SELECT count(*)::text || ':' || COALESCE(max(observed_at)::text, '') FROM jira_issue), (SELECT count(*)::text FROM jira_change),
		(SELECT count(*)::text || ':' || COALESCE(max(observed_at)::text, '') FROM qa_test_case_obs),
		(SELECT count(*)::text || ':' || COALESCE(max(observed_at)::text, '') FROM ci_scan),
		(SELECT count(*)::text || ':' || COALESCE(max(observed_at)::text, '') FROM sonar_analysis),
		(SELECT count(*)::text || ':' || COALESCE(max(last_observed_at)::text, '') FROM security_finding),
		(SELECT count(*)::text || ':' || COALESCE(max(resolved_at)::text, '') FROM identity),
		(SELECT COALESCE(max(id), 0)::text FROM identity_mapping), (SELECT COALESCE(max(id), 0)::text FROM contribution_branch),
		(SELECT COALESCE(max(id), 0)::text || ':' || COALESCE(max(approved_at)::text, '') FROM jira_status_config),
		(SELECT COALESCE(max(id), 0)::text FROM org_snapshot), (SELECT count(*)::text FROM team_scope)))`).Scan(&d)
	return d, err
}

// digest hashes every derived fact of the run in a deterministic order.
func (b *builder) digest(ctx context.Context) (string, error) {
	tables := []struct{ name, cols, order string }{
		{"m_actor", "identity_id, actor_key, class, person_id, method", "identity_id"},
		{"m_commit", "repo_id, sha, actor_key, class, person_id, authored_at, counted, skip_reason, loc_status, added, removed, raw_added, raw_removed, exclusions", "repo_id, sha"},
		{"m_pr", "pull_request_id, actor_key, class, person_id, status, created_at, closed_at, target_ref, completed, cycle_seconds, merged, merge_evidence, reviewed_revisions, revision_by_time, revision_status, qualifying, qualify_note, contribution_ref, loc_status, loc_added, loc_removed, review_status, commenters, rounds_sum, rounds_max, material_revisions, independent_approval", "pull_request_id"},
		{"m_pr_commenter", "pull_request_id, identity_id, actor_key, rounds, threads, by_context, by_time, ambiguous", "pull_request_id, identity_id"},
		{"m_pr_review", "pull_request_id, identity_id, actor_key, class, person_id, approved, comments, vote_events, vote_source", "pull_request_id, identity_id"},
		{"m_bug", "site, issue_id, key, project_id, created_at, state, resolved_at, eligible, exclusion, duration_status, incomplete_reason, running_seconds, elapsed_seconds, reopen_count, qa_detected, module_ids, config_version", "site, issue_id"},
		{"m_test_case", "site, issue_id, module_ids, active, class", "site, issue_id"},
		{"m_analysis", "repo_id, source, project_key, branch, analysis_id, analysed_at, coverage_pct, tests, pass_pct", "repo_id, source, project_key, branch, analysis_id"},
		{"m_finding", "source, finding_id, repo_id, category, severity, status, detected_at, fixed_at", "source, finding_id"},
		{"m_pr_scan", "pull_request_id, status, reason, method, pr_scan_sha, baseline_sha, new_total, new_by_severity", "pull_request_id"},
	}
	var parts []string
	for _, t := range tables {
		var d string
		q := fmt.Sprintf(`SELECT md5(COALESCE(string_agg(md5(x::text), '' ORDER BY %s), '')) FROM (SELECT %s FROM %s WHERE run_id = $1) x`, t.order, t.cols, t.name)
		// the ORDER BY refers to columns of x
		if err := b.tx.QueryRow(ctx, q, b.runID).Scan(&d); err != nil {
			return "", fmt.Errorf("digest %s: %w", t.name, err)
		}
		parts = append(parts, t.name+"="+d)
	}
	sort.Strings(parts)
	return strings.Join(parts, ";"), nil
}
