package main

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const triageDBPathEnv = "TRIAGE_DB_PATH"

type RunRecord struct {
	ID              int64
	StartedAt       time.Time
	DurationMs      int64
	OpenIssues      int
	OpenPRs         int
	UntrackedPRs    int
	DeferredPRs     int
	MulticaCreated  int
	MulticaPromoted int
	MulticaHeld     int
	LimitCommented  int
	ReReviewSent    int
	RoutedMoved     int
	LabelsChanged   int
	ArchivedPRs     int
	Errors          int
}

type StoredPRState struct {
	PRURL              string
	Repo               string
	Number             int
	Author             string
	CreatedAt          time.Time
	FirstSeenAt        time.Time
	LastSeenAt         time.Time
	ClosedAt           time.Time
	IsDraft            bool
	Mergeable          string
	HeadSHA            string
	ReviewDecision     string
	PRLimitCommentedAt time.Time
	MulticaIssueID           string
	MulticaIdentifier        string
	MulticaStatus            string
	LastReReviewKey          string
	LastReReviewCompletedKey string
	LastReReviewCIState      string
	MulticaSyncedAt          time.Time
}

type PREvent struct {
	RunID       int64
	At          time.Time
	PRURL       string
	Author      string
	EventType   string
	AuthorRank  int
	AuthorTotal int
	Detail      string
}

type ContributorSnapshot struct {
	RunID          int64
	At             time.Time
	Author         string
	OpenPRs        int
	DraftPRs       int
	ConflictingPRs int
	HeldPRs        int
}

type RepeatFlooderStat struct {
	Author          string
	FirstWarnedAt   time.Time
	PostWarningPRs  int
	CurrentOpenPRs  int
}

type ContributorStat struct {
	Author         string
	OpenPRs        int
	Delta          int
	DraftPRs       int
	ConflictingPRs int
	HeldPRs        int
}

type StatsReport struct {
	RunCount            int
	FirstRunAt          time.Time
	LastRunAt           time.Time
	AvgDurationMs       float64
	MaxDurationMs       int64
	TotalErrors         int
	TicketsCreated      int
	TicketsPromoted     int
	LimitComments       int
	ReReviewsSent       int
	HeldPRsUnique       int
	HeldAuthorsUnique   int
	PromotedAfterLimit  int
	ClosedAfterLimit    int
	StillHeldOpen       int
	MedianHoldSeconds   float64
	AuthorsDroppedToCap int
	RepeatFlooders      []RepeatFlooderStat
	TopContributors     []ContributorStat
}

// Store abstracts persistence for run diagnostics, PR state, and caching.
type Store interface {
	Close() error
	StartRun(ctx context.Context, startedAt time.Time) (int64, error)
	FinishRun(ctx context.Context, rec RunRecord) error
	SyncOpenPRs(ctx context.Context, runID int64, now time.Time, allPRDetails map[string]PullRequestDetail) (map[string]StoredPRState, error)
	MarkPRLimitCommented(ctx context.Context, prURL string, at time.Time) error
	SaveMulticaTicket(ctx context.Context, prURL, issueID, identifier, status, lastReReviewKey string, syncedAt time.Time) error
	SaveReReviewOutcome(ctx context.Context, prURL, completedKey, ciState string, syncedAt time.Time) error
	ClearMulticaTicket(ctx context.Context, prURL string) error
	RecordPREvent(ctx context.Context, ev PREvent) error
	RecordContributorSnapshots(ctx context.Context, snaps []ContributorSnapshot) error
	GetCache(ctx context.Context, key string, maxAge time.Duration) ([]byte, bool, error)
	SetCache(ctx context.Context, key string, value []byte, now time.Time) error
	DeleteCache(ctx context.Context, key string) error
	QueryStats(ctx context.Context, since time.Time) (StatsReport, error)
}

type noopStore struct{}

func (noopStore) Close() error                                         { return nil }
func (noopStore) StartRun(context.Context, time.Time) (int64, error)   { return 0, nil }
func (noopStore) FinishRun(context.Context, RunRecord) error           { return nil }
func (noopStore) SyncOpenPRs(context.Context, int64, time.Time, map[string]PullRequestDetail) (map[string]StoredPRState, error) {
	return nil, nil
}
func (noopStore) MarkPRLimitCommented(context.Context, string, time.Time) error { return nil }
func (noopStore) SaveMulticaTicket(context.Context, string, string, string, string, string, time.Time) error {
	return nil
}
func (noopStore) SaveReReviewOutcome(context.Context, string, string, string, time.Time) error {
	return nil
}
func (noopStore) ClearMulticaTicket(context.Context, string) error { return nil }
func (noopStore) RecordPREvent(context.Context, PREvent) error                  { return nil }
func (noopStore) RecordContributorSnapshots(context.Context, []ContributorSnapshot) error {
	return nil
}
func (noopStore) GetCache(context.Context, string, time.Duration) ([]byte, bool, error) {
	return nil, false, nil
}
func (noopStore) SetCache(context.Context, string, []byte, time.Time) error { return nil }
func (noopStore) DeleteCache(context.Context, string) error                 { return nil }
func (noopStore) QueryStats(context.Context, time.Time) (StatsReport, error) {
	return StatsReport{}, nil
}

// DefaultDBPath returns the default SQLite path under the user's cache directory.
func DefaultDBPath() string {
	if cacheDir, err := os.UserCacheDir(); err == nil && cacheDir != "" {
		return filepath.Join(cacheDir, "triage-tool", "triage.db")
	}
	return filepath.Join("cache", "triage.db")
}

// SQLiteStore persists diagnostics, PR state, and slow-changing metadata in SQLite.
type SQLiteStore struct {
	db *sql.DB
}

func OpenStore(path string) (*SQLiteStore, error) {
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("create db directory: %w", err)
		}
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", path, err)
	}
	db.SetMaxOpenConns(1)

	pragmas := []string{"PRAGMA foreign_keys = ON;"}
	if path != ":memory:" {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL;", "PRAGMA busy_timeout = 5000;")
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %q: %w", p, err)
		}
	}

	s := &SQLiteStore{db: db}
	if err := s.initSchema(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init schema: %w", err)
	}
	return s, nil
}

func (s *SQLiteStore) Close() error {
	return s.db.Close()
}

func (s *SQLiteStore) initSchema() error {
	const schema = `
CREATE TABLE IF NOT EXISTS runs (
	id               INTEGER PRIMARY KEY AUTOINCREMENT,
	started_at       TEXT NOT NULL,
	duration_ms      INTEGER NOT NULL DEFAULT 0,
	open_issues      INTEGER NOT NULL DEFAULT 0,
	open_prs         INTEGER NOT NULL DEFAULT 0,
	untracked_prs    INTEGER NOT NULL DEFAULT 0,
	deferred_prs     INTEGER NOT NULL DEFAULT 0,
	multica_created  INTEGER NOT NULL DEFAULT 0,
	multica_promoted INTEGER NOT NULL DEFAULT 0,
	multica_held     INTEGER NOT NULL DEFAULT 0,
	limit_commented  INTEGER NOT NULL DEFAULT 0,
	rereview_sent    INTEGER NOT NULL DEFAULT 0,
	routed_moved     INTEGER NOT NULL DEFAULT 0,
	labels_changed   INTEGER NOT NULL DEFAULT 0,
	archived_prs     INTEGER NOT NULL DEFAULT 0,
	errors           INTEGER NOT NULL DEFAULT 0
);

CREATE TABLE IF NOT EXISTS pr_state (
	pr_url                TEXT PRIMARY KEY,
	repo                  TEXT NOT NULL,
	number                INTEGER NOT NULL,
	author                TEXT NOT NULL,
	created_at            TEXT NOT NULL,
	first_seen_at         TEXT NOT NULL,
	last_seen_at          TEXT NOT NULL,
	closed_at             TEXT,
	is_draft              INTEGER NOT NULL,
	mergeable             TEXT NOT NULL,
	head_sha              TEXT NOT NULL,
	review_decision       TEXT NOT NULL,
	pr_limit_commented_at TEXT,
	multica_issue_id           TEXT,
	multica_identifier         TEXT,
	multica_status             TEXT,
	last_rereview_key          TEXT,
	last_rereview_completed_key TEXT,
	last_rereview_ci_state     TEXT,
	multica_synced_at          TEXT
);

CREATE TABLE IF NOT EXISTS pr_events (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id       INTEGER NOT NULL REFERENCES runs(id),
	at           TEXT NOT NULL,
	pr_url       TEXT NOT NULL,
	author       TEXT NOT NULL,
	event_type   TEXT NOT NULL,
	author_rank  INTEGER NOT NULL DEFAULT 0,
	author_total INTEGER NOT NULL DEFAULT 0,
	detail       TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS idx_pr_events_at ON pr_events(at);
CREATE INDEX IF NOT EXISTS idx_pr_events_author ON pr_events(author, at);
CREATE INDEX IF NOT EXISTS idx_pr_events_pr_url ON pr_events(pr_url, at);

CREATE TABLE IF NOT EXISTS contributor_snapshots (
	run_id          INTEGER NOT NULL REFERENCES runs(id),
	at              TEXT NOT NULL,
	author          TEXT NOT NULL,
	open_prs        INTEGER NOT NULL,
	draft_prs       INTEGER NOT NULL,
	conflicting_prs INTEGER NOT NULL,
	held_prs        INTEGER NOT NULL,
	PRIMARY KEY (run_id, author)
);

CREATE TABLE IF NOT EXISTS gh_cache (
	cache_key  TEXT PRIMARY KEY,
	value_json BLOB NOT NULL,
	updated_at TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return err
	}
	return s.ensurePRStateColumns()
}

func (s *SQLiteStore) ensurePRStateColumns() error {
	rows, err := s.db.Query(`PRAGMA table_info(pr_state)`)
	if err != nil {
		return fmt.Errorf("inspect pr_state columns: %w", err)
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull, pk int
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan pr_state column: %w", err)
		}
		existing[name] = true
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if err := rows.Err(); err != nil {
		return err
	}

	migrations := []struct {
		name string
		stmt string
	}{
		{
			name: "last_rereview_completed_key",
			stmt: `ALTER TABLE pr_state ADD COLUMN last_rereview_completed_key TEXT`,
		},
		{
			name: "last_rereview_ci_state",
			stmt: `ALTER TABLE pr_state ADD COLUMN last_rereview_ci_state TEXT`,
		},
	}
	for _, m := range migrations {
		if existing[m.name] {
			continue
		}
		if _, err := s.db.Exec(m.stmt); err != nil {
			return fmt.Errorf("add pr_state.%s: %w", m.name, err)
		}
	}
	return nil
}

// normalizeCIStateForStore distinguishes a pre-migration empty column ("") from
// a re-review performed on a PR that had no CI status rollup ("NONE").
func normalizeCIStateForStore(ciState string) string {
	return cmp.Or(ciState, "NONE")
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func parseStoredTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func nullableTime(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *SQLiteStore) StartRun(ctx context.Context, startedAt time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO runs (started_at) VALUES (?)`,
		fmtTime(startedAt),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *SQLiteStore) FinishRun(ctx context.Context, rec RunRecord) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE runs SET
	duration_ms = ?,
	open_issues = ?,
	open_prs = ?,
	untracked_prs = ?,
	deferred_prs = ?,
	multica_created = ?,
	multica_promoted = ?,
	multica_held = ?,
	limit_commented = ?,
	rereview_sent = ?,
	routed_moved = ?,
	labels_changed = ?,
	archived_prs = ?,
	errors = ?
WHERE id = ?`,
		rec.DurationMs,
		rec.OpenIssues,
		rec.OpenPRs,
		rec.UntrackedPRs,
		rec.DeferredPRs,
		rec.MulticaCreated,
		rec.MulticaPromoted,
		rec.MulticaHeld,
		rec.LimitCommented,
		rec.ReReviewSent,
		rec.RoutedMoved,
		rec.LabelsChanged,
		rec.ArchivedPRs,
		rec.Errors,
		rec.ID,
	)
	return err
}

func (s *SQLiteStore) SyncOpenPRs(ctx context.Context, runID int64, now time.Time, allPRDetails map[string]PullRequestDetail) (map[string]StoredPRState, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, `
SELECT
	pr_url, repo, number, author, created_at, first_seen_at, last_seen_at,
	COALESCE(closed_at, ''), is_draft, mergeable, head_sha, review_decision,
	COALESCE(pr_limit_commented_at, ''), COALESCE(multica_issue_id, ''),
	COALESCE(multica_identifier, ''), COALESCE(multica_status, ''),
	COALESCE(last_rereview_key, ''), COALESCE(last_rereview_completed_key, ''),
	COALESCE(last_rereview_ci_state, ''), COALESCE(multica_synced_at, '')
FROM pr_state`)
	if err != nil {
		return nil, err
	}

	existing := make(map[string]StoredPRState)
	for rows.Next() {
		var st StoredPRState
		var createdAt, firstSeen, lastSeen, closedAt, limitAt, syncedAt string
		var isDraft int
		if err := rows.Scan(
			&st.PRURL, &st.Repo, &st.Number, &st.Author, &createdAt, &firstSeen, &lastSeen,
			&closedAt, &isDraft, &st.Mergeable, &st.HeadSHA, &st.ReviewDecision,
			&limitAt, &st.MulticaIssueID, &st.MulticaIdentifier, &st.MulticaStatus,
			&st.LastReReviewKey, &st.LastReReviewCompletedKey, &st.LastReReviewCIState, &syncedAt,
		); err != nil {
			_ = rows.Close()
			return nil, err
		}
		st.CreatedAt = parseStoredTime(createdAt)
		st.FirstSeenAt = parseStoredTime(firstSeen)
		st.LastSeenAt = parseStoredTime(lastSeen)
		st.ClosedAt = parseStoredTime(closedAt)
		st.IsDraft = isDraft != 0
		st.PRLimitCommentedAt = parseStoredTime(limitAt)
		st.MulticaSyncedAt = parseStoredTime(syncedAt)
		existing[st.PRURL] = st
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	nowStr := fmtTime(now)
	out := make(map[string]StoredPRState, len(allPRDetails))

	upsertStmt, err := tx.PrepareContext(ctx, `
INSERT INTO pr_state (
	pr_url, repo, number, author, created_at, first_seen_at, last_seen_at, closed_at,
	is_draft, mergeable, head_sha, review_decision, pr_limit_commented_at
) VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?, ?, ?)
ON CONFLICT(pr_url) DO UPDATE SET
	repo = excluded.repo,
	number = excluded.number,
	author = excluded.author,
	created_at = excluded.created_at,
	last_seen_at = excluded.last_seen_at,
	closed_at = NULL,
	is_draft = excluded.is_draft,
	mergeable = excluded.mergeable,
	head_sha = excluded.head_sha,
	review_decision = excluded.review_decision,
	pr_limit_commented_at = COALESCE(pr_state.pr_limit_commented_at, excluded.pr_limit_commented_at)`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = upsertStmt.Close() }()

	for url, pr := range allPRDetails {
		repo := pr.Repository
		_, numStr, ok := parsePRRepoAndNumber(url)
		num := 0
		if ok {
			num, _ = strconv.Atoi(numStr)
		}
		if repo == "" {
			if owner, r, ok := parseOwnerAndRepo(url); ok {
				repo = owner + "/" + r
			}
		}

		prev, hadPrev := existing[url]
		st := prev
		st.PRURL = url
		st.Repo = repo
		st.Number = num
		st.Author = pr.Author
		st.CreatedAt = pr.CreatedAt.UTC()
		if !hadPrev || st.FirstSeenAt.IsZero() {
			st.FirstSeenAt = now.UTC()
		}
		st.LastSeenAt = now.UTC()
		st.ClosedAt = time.Time{}
		st.IsDraft = pr.IsDraft
		st.Mergeable = pr.Mergeable
		st.HeadSHA = pr.HeadRefOid
		st.ReviewDecision = pr.ReviewDecision

		var limitAtStr string
		if !st.PRLimitCommentedAt.IsZero() {
			limitAtStr = fmtTime(st.PRLimitCommentedAt)
		} else if pr.HasPRLimitComment {
			st.PRLimitCommentedAt = now.UTC()
			limitAtStr = nowStr
		}

		if _, err := upsertStmt.ExecContext(ctx,
			url, repo, num, pr.Author, fmtTime(st.CreatedAt), fmtTime(st.FirstSeenAt), nowStr,
			boolToInt(pr.IsDraft), pr.Mergeable, pr.HeadRefOid, pr.ReviewDecision, nullableTime(limitAtStr),
		); err != nil {
			return nil, err
		}
		out[url] = st
	}

	if len(allPRDetails) > 0 {
		closeStmt, err := tx.PrepareContext(ctx, `UPDATE pr_state SET closed_at = ? WHERE pr_url = ?`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = closeStmt.Close() }()

		eventStmt, err := tx.PrepareContext(ctx, `
INSERT INTO pr_events (run_id, at, pr_url, author, event_type, author_rank, author_total, detail)
VALUES (?, ?, ?, ?, 'closed', 0, 0, ?)`)
		if err != nil {
			return nil, err
		}
		defer func() { _ = eventStmt.Close() }()

		for url, st := range existing {
			if !st.ClosedAt.IsZero() {
				continue
			}
			if _, stillOpen := allPRDetails[url]; stillOpen {
				continue
			}
			if _, err := closeStmt.ExecContext(ctx, nowStr, url); err != nil {
				return nil, err
			}
			if runID > 0 {
				detail := ""
				if !st.PRLimitCommentedAt.IsZero() {
					detail = "previously_held"
				}
				if _, err := eventStmt.ExecContext(ctx, runID, nowStr, url, st.Author, detail); err != nil {
					return nil, err
				}
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *SQLiteStore) MarkPRLimitCommented(ctx context.Context, prURL string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE pr_state
SET pr_limit_commented_at = COALESCE(pr_limit_commented_at, ?)
WHERE pr_url = ?`,
		fmtTime(at), prURL,
	)
	return err
}

func (s *SQLiteStore) SaveMulticaTicket(ctx context.Context, prURL, issueID, identifier, status, lastReReviewKey string, syncedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE pr_state SET
	multica_issue_id = CASE WHEN ? != '' THEN ? ELSE multica_issue_id END,
	multica_identifier = CASE WHEN ? != '' THEN ? ELSE multica_identifier END,
	multica_status = CASE WHEN ? != '' THEN ? ELSE multica_status END,
	last_rereview_key = CASE WHEN ? != '' THEN ? ELSE last_rereview_key END,
	multica_synced_at = ?
WHERE pr_url = ?`,
		issueID, issueID,
		identifier, identifier,
		status, status,
		lastReReviewKey, lastReReviewKey,
		fmtTime(syncedAt),
		prURL,
	)
	return err
}

func (s *SQLiteStore) SaveReReviewOutcome(ctx context.Context, prURL, completedKey, ciState string, syncedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE pr_state SET
	last_rereview_completed_key = CASE WHEN ? != '' THEN ? ELSE last_rereview_completed_key END,
	last_rereview_ci_state = CASE WHEN ? != '' THEN ? ELSE last_rereview_ci_state END,
	multica_synced_at = ?
WHERE pr_url = ?`,
		completedKey, completedKey,
		ciState, ciState,
		fmtTime(syncedAt),
		prURL,
	)
	return err
}

func (s *SQLiteStore) ClearMulticaTicket(ctx context.Context, prURL string) error {
	_, err := s.db.ExecContext(ctx, `
UPDATE pr_state SET
	multica_issue_id = NULL,
	multica_identifier = NULL,
	multica_status = NULL,
	last_rereview_key = NULL,
	last_rereview_completed_key = NULL,
	last_rereview_ci_state = NULL,
	multica_synced_at = NULL
WHERE pr_url = ?`,
		prURL,
	)
	return err
}

func (s *SQLiteStore) RecordPREvent(ctx context.Context, ev PREvent) error {
	if ev.RunID == 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO pr_events (run_id, at, pr_url, author, event_type, author_rank, author_total, detail)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		ev.RunID, fmtTime(ev.At), ev.PRURL, ev.Author, ev.EventType, ev.AuthorRank, ev.AuthorTotal, ev.Detail,
	)
	return err
}

func (s *SQLiteStore) RecordContributorSnapshots(ctx context.Context, snaps []ContributorSnapshot) error {
	if len(snaps) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	stmt, err := tx.PrepareContext(ctx, `
INSERT OR REPLACE INTO contributor_snapshots (run_id, at, author, open_prs, draft_prs, conflicting_prs, held_prs)
VALUES (?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer func() { _ = stmt.Close() }()

	for _, snap := range snaps {
		if snap.RunID == 0 {
			continue
		}
		if _, err := stmt.ExecContext(ctx,
			snap.RunID, fmtTime(snap.At), snap.Author, snap.OpenPRs, snap.DraftPRs, snap.ConflictingPRs, snap.HeldPRs,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *SQLiteStore) GetCache(ctx context.Context, key string, maxAge time.Duration) ([]byte, bool, error) {
	var val []byte
	var updatedAt string
	err := s.db.QueryRowContext(ctx,
		`SELECT value_json, updated_at FROM gh_cache WHERE cache_key = ?`,
		key,
	).Scan(&val, &updatedAt)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	ts := parseStoredTime(updatedAt)
	if ts.IsZero() || (maxAge > 0 && time.Since(ts) > maxAge) {
		return nil, false, nil
	}
	return val, true, nil
}

func (s *SQLiteStore) SetCache(ctx context.Context, key string, value []byte, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `
INSERT INTO gh_cache (cache_key, value_json, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(cache_key) DO UPDATE SET
	value_json = excluded.value_json,
	updated_at = excluded.updated_at`,
		key, value, fmtTime(now),
	)
	return err
}

func (s *SQLiteStore) DeleteCache(ctx context.Context, key string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM gh_cache WHERE cache_key = ?`, key)
	return err
}

func (s *SQLiteStore) QueryStats(ctx context.Context, since time.Time) (StatsReport, error) {
	var r StatsReport
	sinceStr := fmtTime(since)

	var firstRun, lastRun sql.NullString
	var avgDur sql.NullFloat64
	var maxDur sql.NullInt64
	var totalErrors, created, promoted, comments, rereviews sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
SELECT
	COUNT(*),
	MIN(started_at),
	MAX(started_at),
	AVG(duration_ms),
	MAX(duration_ms),
	SUM(errors),
	SUM(multica_created),
	SUM(multica_promoted),
	SUM(limit_commented),
	SUM(rereview_sent)
FROM runs
WHERE started_at >= ?`, sinceStr).Scan(
		&r.RunCount, &firstRun, &lastRun, &avgDur, &maxDur,
		&totalErrors, &created, &promoted, &comments, &rereviews,
	)
	if err != nil {
		return r, err
	}
	r.FirstRunAt = parseStoredTime(firstRun.String)
	r.LastRunAt = parseStoredTime(lastRun.String)
	r.AvgDurationMs = avgDur.Float64
	r.MaxDurationMs = maxDur.Int64
	r.TotalErrors = int(totalErrors.Int64)
	r.TicketsCreated = int(created.Int64)
	r.TicketsPromoted = int(promoted.Int64)
	r.LimitComments = int(comments.Int64)
	r.ReReviewsSent = int(rereviews.Int64)

	// Held PRs & authors with commented_limit events in window.
	if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT pr_url), COUNT(DISTINCT author)
FROM pr_events
WHERE event_type = 'commented_limit' AND at >= ?`, sinceStr).Scan(
		&r.HeldPRsUnique, &r.HeldAuthorsUnique,
	); err != nil {
		return r, err
	}

	// Held PR outcomes from pr_state + promoted events.
	rows, err := s.db.QueryContext(ctx, `
SELECT
	p.pr_url,
	p.pr_limit_commented_at,
	COALESCE(p.closed_at, ''),
	COALESCE((
		SELECT MIN(e.at) FROM pr_events e
		WHERE e.pr_url = p.pr_url AND e.event_type = 'promoted' AND e.at >= p.pr_limit_commented_at
	), '')
FROM pr_state p
WHERE p.pr_limit_commented_at IS NOT NULL AND p.pr_limit_commented_at >= ?`, sinceStr)
	if err != nil {
		return r, err
	}
	var holdSeconds []float64
	for rows.Next() {
		var prURL, limitAtStr, closedAtStr, promotedAtStr string
		if err := rows.Scan(&prURL, &limitAtStr, &closedAtStr, &promotedAtStr); err != nil {
			_ = rows.Close()
			return r, err
		}
		limitAt := parseStoredTime(limitAtStr)
		promotedAt := parseStoredTime(promotedAtStr)
		closedAt := parseStoredTime(closedAtStr)
		switch {
		case !promotedAt.IsZero():
			r.PromotedAfterLimit++
			if !limitAt.IsZero() && !promotedAt.Before(limitAt) {
				holdSeconds = append(holdSeconds, promotedAt.Sub(limitAt).Seconds())
			}
		case !closedAt.IsZero():
			r.ClosedAfterLimit++
			if !limitAt.IsZero() && !closedAt.Before(limitAt) {
				holdSeconds = append(holdSeconds, closedAt.Sub(limitAt).Seconds())
			}
		default:
			r.StillHeldOpen++
		}
	}
	if err := rows.Close(); err != nil {
		return r, err
	}
	if err := rows.Err(); err != nil {
		return r, err
	}
	if len(holdSeconds) > 0 {
		slices.Sort(holdSeconds)
		mid := len(holdSeconds) / 2
		if len(holdSeconds)%2 == 1 {
			r.MedianHoldSeconds = holdSeconds[mid]
		} else {
			r.MedianHoldSeconds = (holdSeconds[mid-1] + holdSeconds[mid]) / 2
		}
	}

	// Earliest commented_limit event per author in window.
	warnRows, err := s.db.QueryContext(ctx, `
SELECT author, MIN(at)
FROM pr_events
WHERE event_type = 'commented_limit' AND at >= ?
GROUP BY author`, sinceStr)
	if err != nil {
		return r, err
	}
	firstWarnByAuthor := make(map[string]time.Time)
	for warnRows.Next() {
		var author, atStr string
		if err := warnRows.Scan(&author, &atStr); err != nil {
			_ = warnRows.Close()
			return r, err
		}
		firstWarnByAuthor[author] = parseStoredTime(atStr)
	}
	if err := warnRows.Close(); err != nil {
		return r, err
	}
	if err := warnRows.Err(); err != nil {
		return r, err
	}

	var latestRunID sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM runs WHERE started_at >= ?`, sinceStr).Scan(&latestRunID); err != nil {
		return r, err
	}

	latestOpen := make(map[string]int)
	if latestRunID.Valid {
		topRows, err := s.db.QueryContext(ctx, `
SELECT cs.author, cs.open_prs, cs.draft_prs, cs.conflicting_prs, cs.held_prs
FROM contributor_snapshots cs
WHERE cs.run_id = ?
ORDER BY cs.open_prs DESC, cs.author ASC`, latestRunID.Int64)
		if err != nil {
			return r, err
		}
		var allLatest []ContributorStat
		for topRows.Next() {
			var cs ContributorStat
			if err := topRows.Scan(&cs.Author, &cs.OpenPRs, &cs.DraftPRs, &cs.ConflictingPRs, &cs.HeldPRs); err != nil {
				_ = topRows.Close()
				return r, err
			}
			latestOpen[cs.Author] = cs.OpenPRs
			allLatest = append(allLatest, cs)
		}
		if err := topRows.Close(); err != nil {
			return r, err
		}
		if err := topRows.Err(); err != nil {
			return r, err
		}

		// Compute delta vs earliest snapshot for each author in window.
		earliestRows, err := s.db.QueryContext(ctx, `
SELECT cs.author, cs.open_prs
FROM contributor_snapshots cs
JOIN (
	SELECT author, MIN(run_id) AS min_run
	FROM contributor_snapshots
	WHERE at >= ?
	GROUP BY author
) first_cs ON cs.author = first_cs.author AND cs.run_id = first_cs.min_run`, sinceStr)
		if err != nil {
			return r, err
		}
		earliestOpen := make(map[string]int)
		for earliestRows.Next() {
			var author string
			var openPRs int
			if err := earliestRows.Scan(&author, &openPRs); err != nil {
				_ = earliestRows.Close()
				return r, err
			}
			earliestOpen[author] = openPRs
		}
		if err := earliestRows.Close(); err != nil {
			return r, err
		}
		if err := earliestRows.Err(); err != nil {
			return r, err
		}

		for i := range allLatest {
			if prev, ok := earliestOpen[allLatest[i].Author]; ok {
				allLatest[i].Delta = allLatest[i].OpenPRs - prev
			}
		}
		if len(allLatest) > 15 {
			allLatest = allLatest[:15]
		}
		r.TopContributors = allLatest
	}

	// Authors dropped to <= maxOpenPRsPerContributor & repeat flooders.
	for author, firstWarn := range firstWarnByAuthor {
		warnStr := fmtTime(firstWarn)

		var dropped int
		if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(*) FROM contributor_snapshots
WHERE author = ? AND at > ? AND open_prs <= ?`,
			author, warnStr, maxOpenPRsPerContributor,
		).Scan(&dropped); err != nil {
			return r, err
		}
		if dropped > 0 {
			r.AuthorsDroppedToCap++
		} else if latestRunID.Valid {
			if _, stillInSnapshots := latestOpen[author]; !stillInSnapshots && !r.LastRunAt.IsZero() && r.LastRunAt.After(firstWarn) {
				// Snapshots only record authors with >= 2 open PRs; disappearing after warning implies <= 1.
				r.AuthorsDroppedToCap++
			}
		}

		var postWarnCount int
		if err := s.db.QueryRowContext(ctx, `
SELECT COUNT(DISTINCT e.pr_url)
FROM pr_events e
JOIN pr_state p ON p.pr_url = e.pr_url
WHERE e.author = ?
  AND e.event_type = 'commented_limit'
  AND e.at >= ?
  AND p.created_at > ?`,
			author, sinceStr, warnStr,
		).Scan(&postWarnCount); err != nil {
			return r, err
		}
		if postWarnCount > 0 {
			r.RepeatFlooders = append(r.RepeatFlooders, RepeatFlooderStat{
				Author:         author,
				FirstWarnedAt:  firstWarn,
				PostWarningPRs: postWarnCount,
				CurrentOpenPRs: latestOpen[author],
			})
		}
	}
	slices.SortFunc(r.RepeatFlooders, func(a, b RepeatFlooderStat) int {
		if c := cmp.Compare(b.PostWarningPRs, a.PostWarningPRs); c != 0 {
			return c
		}
		return cmp.Compare(a.Author, b.Author)
	})

	return r, nil
}

// resolveStorePath resolves the DB path from CLI flag or TRIAGE_DB_PATH.
// disabled is true when persistence is explicitly turned off.
func resolveStorePath(flagPath string) (path string, disabled bool, explicit bool) {
	if flagPath != "" {
		return flagPath, false, true
	}
	envPath := strings.TrimSpace(os.Getenv(triageDBPathEnv))
	switch strings.ToLower(envPath) {
	case "off", "none", "false", "0":
		return "", true, true
	case "":
		return DefaultDBPath(), false, false
	default:
		return envPath, false, true
	}
}
