package main

import (
	"slices"
	"testing"
	"time"
)

func TestSQLiteStore_SyncOpenPRsAndDurability(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Hour)
	t2 := t0.Add(4 * time.Hour)

	run1, err := store.StartRun(ctx, t0)
	if err != nil {
		t.Fatalf("StartRun(1) error = %v", err)
	}

	u1 := "https://github.com/kubescape/repo1/pull/1"
	u2 := "https://github.com/kubescape/repo1/pull/2"
	states, err := store.SyncOpenPRs(ctx, run1, t0, map[string]PullRequestDetail{
		u1: {URL: u1, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0.Add(-time.Hour), HeadRefOid: "aaa1111", HasPRLimitComment: true},
		u2: {URL: u2, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0, HeadRefOid: "bbb2222"},
	})
	if err != nil {
		t.Fatalf("SyncOpenPRs(1) error = %v", err)
	}
	if states[u1].PRLimitCommentedAt.IsZero() {
		t.Errorf("expected u1 PRLimitCommentedAt backfilled from HasPRLimitComment")
	}
	if !states[u2].PRLimitCommentedAt.IsZero() {
		t.Errorf("expected u2 PRLimitCommentedAt empty, got %v", states[u2].PRLimitCommentedAt)
	}

	if err := store.SaveMulticaTicket(ctx, u2, "iss-2", "KUB-2", "in_review", "bbb2222", t0); err != nil {
		t.Fatalf("SaveMulticaTicket() error = %v", err)
	}
	// Passing empty lastReReviewKey must preserve existing key.
	if err := store.SaveMulticaTicket(ctx, u2, "iss-2", "KUB-2", "done", "", t0.Add(time.Minute)); err != nil {
		t.Fatalf("SaveMulticaTicket(preserve) error = %v", err)
	}

	if err := store.SaveReReviewOutcome(ctx, u2, "bbb2222", "PENDING", t0.Add(2*time.Minute)); err != nil {
		t.Fatalf("SaveReReviewOutcome() error = %v", err)
	}
	// Passing empty ciState must preserve existing LastReReviewCIState.
	if err := store.SaveReReviewOutcome(ctx, u2, "bbb2222-done", "", t0.Add(3*time.Minute)); err != nil {
		t.Fatalf("SaveReReviewOutcome(preserve) error = %v", err)
	}

	// Run 2: u1 disappears (closed), u2 stays open with HasPRLimitComment=false on u1 if reopened later.
	run2, err := store.StartRun(ctx, t1)
	if err != nil {
		t.Fatalf("StartRun(2) error = %v", err)
	}
	states, err = store.SyncOpenPRs(ctx, run2, t1, map[string]PullRequestDetail{
		u2: {URL: u2, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0, HeadRefOid: "bbb3333"},
	})
	if err != nil {
		t.Fatalf("SyncOpenPRs(2) error = %v", err)
	}
	if states[u2].MulticaIssueID != "iss-2" || states[u2].MulticaStatus != "done" || states[u2].LastReReviewKey != "bbb2222" ||
		states[u2].LastReReviewCompletedKey != "bbb2222-done" || states[u2].LastReReviewCIState != "PENDING" {
		t.Errorf("expected preserved Multica fields on u2, got %+v", states[u2])
	}
	if !states[u2].FirstSeenAt.Equal(t0) {
		t.Errorf("expected u2 FirstSeenAt=%v, got %v", t0, states[u2].FirstSeenAt)
	}

	// Run 3: u1 reopens with HasPRLimitComment=false -> closed_at clears, PRLimitCommentedAt survives.
	run3, err := store.StartRun(ctx, t2)
	if err != nil {
		t.Fatalf("StartRun(3) error = %v", err)
	}
	states, err = store.SyncOpenPRs(ctx, run3, t2, map[string]PullRequestDetail{
		u1: {URL: u1, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0.Add(-time.Hour), HeadRefOid: "aaa1111", HasPRLimitComment: false},
		u2: {URL: u2, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0, HeadRefOid: "bbb3333"},
	})
	if err != nil {
		t.Fatalf("SyncOpenPRs(3) error = %v", err)
	}
	if !states[u1].ClosedAt.IsZero() {
		t.Errorf("expected reopened u1 ClosedAt cleared, got %v", states[u1].ClosedAt)
	}
	if !states[u1].PRLimitCommentedAt.Equal(t0) {
		t.Errorf("expected durable PRLimitCommentedAt=%v on u1, got %v", t0, states[u1].PRLimitCommentedAt)
	}

	// Verify closed event recorded with previously_held detail.
	var detail string
	if err := store.db.QueryRowContext(ctx, `SELECT detail FROM pr_events WHERE pr_url = ? AND event_type = 'closed'`, u1).Scan(&detail); err != nil {
		t.Fatalf("query closed event: %v", err)
	}
	if detail != "previously_held" {
		t.Errorf("closed event detail = %q, want %q", detail, "previously_held")
	}

	// Verify ClearMulticaTicket clears cached ticket state.
	if err := store.ClearMulticaTicket(ctx, u2); err != nil {
		t.Fatalf("ClearMulticaTicket() error = %v", err)
	}
	states, err = store.SyncOpenPRs(ctx, run3, t2, map[string]PullRequestDetail{
		u2: {URL: u2, Repository: "kubescape/repo1", Author: "alice", CreatedAt: t0, HeadRefOid: "bbb3333"},
	})
	if err != nil {
		t.Fatalf("SyncOpenPRs(4) error = %v", err)
	}
	if states[u2].MulticaIssueID != "" || states[u2].LastReReviewKey != "" ||
		states[u2].LastReReviewCompletedKey != "" || states[u2].LastReReviewCIState != "" {
		t.Errorf("expected cleared Multica fields on u2, got %+v", states[u2])
	}
}

func TestSQLiteStore_CacheTTL(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	if err := store.SetCache(ctx, "k1", []byte(`"v1"`), time.Now().UTC()); err != nil {
		t.Fatalf("SetCache(k1) error = %v", err)
	}
	val, ok, err := store.GetCache(ctx, "k1", time.Hour)
	if err != nil || !ok || string(val) != `"v1"` {
		t.Fatalf("GetCache(k1) = (%q, %v, %v), want (\"v1\", true, nil)", val, ok, err)
	}

	if err := store.SetCache(ctx, "k-old", []byte(`"old"`), time.Now().UTC().Add(-2*time.Hour)); err != nil {
		t.Fatalf("SetCache(k-old) error = %v", err)
	}
	if _, ok, err := store.GetCache(ctx, "k-old", time.Hour); err != nil || ok {
		t.Fatalf("expected k-old expired, got ok=%v err=%v", ok, err)
	}

	if err := store.DeleteCache(ctx, "k1"); err != nil {
		t.Fatalf("DeleteCache(k1) error = %v", err)
	}
	if _, ok, err := store.GetCache(ctx, "k1", time.Hour); err != nil || ok {
		t.Fatalf("expected k1 deleted, got ok=%v err=%v", ok, err)
	}
}

func TestSQLiteStore_QueryStats(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Hour)
	t2 := t0.Add(4 * time.Hour)

	// Run 1: alice warned on PR 6 (held), bob warned on PR 6 (held).
	r1, _ := store.StartRun(ctx, t0)
	_ = store.FinishRun(ctx, RunRecord{ID: r1, DurationMs: 2000, MulticaCreated: 10, LimitCommented: 2, Errors: 1})
	aliceP6 := "https://github.com/kubescape/r/pull/6"
	aliceP7 := "https://github.com/kubescape/r/pull/7" // opened after warning
	bobP6 := "https://github.com/kubescape/r/pull/16"
	_, _ = store.SyncOpenPRs(ctx, r1, t0, map[string]PullRequestDetail{
		aliceP6: {URL: aliceP6, Author: "alice", CreatedAt: t0.Add(-time.Hour)},
		bobP6:   {URL: bobP6, Author: "bob", CreatedAt: t0.Add(-time.Hour)},
	})
	_ = store.MarkPRLimitCommented(ctx, aliceP6, t0)
	_ = store.MarkPRLimitCommented(ctx, bobP6, t0)
	_ = store.RecordPREvent(ctx, PREvent{RunID: r1, At: t0, PRURL: aliceP6, Author: "alice", EventType: "commented_limit", AuthorRank: 5, AuthorTotal: 6})
	_ = store.RecordPREvent(ctx, PREvent{RunID: r1, At: t0, PRURL: bobP6, Author: "bob", EventType: "commented_limit", AuthorRank: 5, AuthorTotal: 6})
	_ = store.RecordContributorSnapshots(ctx, []ContributorSnapshot{
		{RunID: r1, At: t0, Author: "alice", OpenPRs: 6, HeldPRs: 1},
		{RunID: r1, At: t0, Author: "bob", OpenPRs: 6, HeldPRs: 1},
	})

	// Run 2: alice opened PR 7 after warning (while over cap, hit commented_limit);
	// bob complied, dropped to 4, promoted bobP6, and opened compliant bobP7 (no commented_limit).
	r2, _ := store.StartRun(ctx, t1)
	_ = store.FinishRun(ctx, RunRecord{ID: r2, DurationMs: 4000, MulticaPromoted: 1, ReReviewSent: 3})
	bobP7 := "https://github.com/kubescape/r/pull/17" // opened after complying (under cap)
	_, _ = store.SyncOpenPRs(ctx, r2, t1, map[string]PullRequestDetail{
		aliceP6: {URL: aliceP6, Author: "alice", CreatedAt: t0.Add(-time.Hour)},
		aliceP7: {URL: aliceP7, Author: "alice", CreatedAt: t0.Add(time.Hour)},
		bobP6:   {URL: bobP6, Author: "bob", CreatedAt: t0.Add(-time.Hour)},
		bobP7:   {URL: bobP7, Author: "bob", CreatedAt: t0.Add(time.Hour)},
	})
	_ = store.MarkPRLimitCommented(ctx, aliceP7, t1)
	_ = store.RecordPREvent(ctx, PREvent{RunID: r2, At: t1, PRURL: aliceP7, Author: "alice", EventType: "commented_limit", AuthorRank: 6, AuthorTotal: 7})
	_ = store.RecordPREvent(ctx, PREvent{RunID: r2, At: t1, PRURL: bobP6, Author: "bob", EventType: "promoted", AuthorRank: 3, AuthorTotal: 4})
	_ = store.RecordContributorSnapshots(ctx, []ContributorSnapshot{
		{RunID: r2, At: t1, Author: "alice", OpenPRs: 7, DraftPRs: 1, ConflictingPRs: 2, HeldPRs: 2},
		{RunID: r2, At: t1, Author: "bob", OpenPRs: 4, HeldPRs: 0},
	})

	// Run 3: aliceP6 closed at t2.
	r3, _ := store.StartRun(ctx, t2)
	_ = store.FinishRun(ctx, RunRecord{ID: r3, DurationMs: 6000})
	_, _ = store.SyncOpenPRs(ctx, r3, t2, map[string]PullRequestDetail{
		aliceP7: {URL: aliceP7, Author: "alice", CreatedAt: t0.Add(time.Hour)},
		bobP6:   {URL: bobP6, Author: "bob", CreatedAt: t0.Add(-time.Hour)},
		bobP7:   {URL: bobP7, Author: "bob", CreatedAt: t0.Add(time.Hour)},
	})
	_ = store.RecordContributorSnapshots(ctx, []ContributorSnapshot{
		{RunID: r3, At: t2, Author: "alice", OpenPRs: 6, DraftPRs: 1, ConflictingPRs: 1, HeldPRs: 1},
		{RunID: r3, At: t2, Author: "bob", OpenPRs: 4, HeldPRs: 0},
	})

	rep, err := store.QueryStats(ctx, t0.Add(-time.Hour))
	if err != nil {
		t.Fatalf("QueryStats() error = %v", err)
	}
	if rep.RunCount != 3 || rep.AvgDurationMs != 4000 || rep.MaxDurationMs != 6000 || rep.TotalErrors != 1 {
		t.Errorf("unexpected run stats: %+v", rep)
	}
	if rep.TicketsCreated != 10 || rep.TicketsPromoted != 1 || rep.LimitComments != 2 || rep.ReReviewsSent != 3 {
		t.Errorf("unexpected multica totals: %+v", rep)
	}
	if rep.HeldPRsUnique != 3 || rep.HeldAuthorsUnique != 2 {
		t.Errorf("unexpected held counts: %+v", rep)
	}
	if rep.PromotedAfterLimit != 1 || rep.ClosedAfterLimit != 1 || rep.StillHeldOpen != 1 {
		t.Errorf("unexpected held outcomes: %+v", rep)
	}
	// Median of 2h (7200s) and 4h (14400s) = 3h (10800s).
	if rep.MedianHoldSeconds != 10800 {
		t.Errorf("MedianHoldSeconds = %v, want 10800", rep.MedianHoldSeconds)
	}
	if rep.AuthorsDroppedToCap != 1 {
		t.Errorf("AuthorsDroppedToCap = %d, want 1", rep.AuthorsDroppedToCap)
	}
	wantFlooders := []RepeatFlooderStat{
		{Author: "alice", FirstWarnedAt: t0, PostWarningPRs: 1, CurrentOpenPRs: 6},
	}
	if !slices.Equal(rep.RepeatFlooders, wantFlooders) {
		t.Errorf("RepeatFlooders = %+v, want %+v", rep.RepeatFlooders, wantFlooders)
	}
	if len(rep.TopContributors) != 2 || rep.TopContributors[0].Author != "alice" || rep.TopContributors[0].Delta != 0 ||
		rep.TopContributors[1].Author != "bob" || rep.TopContributors[1].Delta != -2 {
		t.Errorf("TopContributors = %+v, want alice(0) and bob(-2)", rep.TopContributors)
	}
}

func TestSQLiteStore_LegacyMigration(t *testing.T) {
	ctx := t.Context()
	dbPath := t.TempDir() + "/legacy.db"

	legacy, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore(seed) error = %v", err)
	}
	// Recreate pr_state without the two newly introduced columns to simulate an existing DB.
	if _, err := legacy.db.Exec(`
DROP TABLE pr_state;
CREATE TABLE pr_state (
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
	multica_issue_id      TEXT,
	multica_identifier    TEXT,
	multica_status        TEXT,
	last_rereview_key     TEXT,
	multica_synced_at     TEXT
);
INSERT INTO pr_state (
	pr_url, repo, number, author, created_at, first_seen_at, last_seen_at,
	is_draft, mergeable, head_sha, review_decision, last_rereview_key
) VALUES (
	'https://github.com/kubescape/repo1/pull/42', 'kubescape/repo1', 42, 'alice',
	'2026-12-20T10:00:00Z', '2026-12-20T10:00:00Z', '2026-12-20T10:00:00Z',
	0, 'MERGEABLE', 'abc1234', 'CHANGES_REQUESTED', 'abc1234'
);`); err != nil {
		t.Fatalf("seed legacy schema: %v", err)
	}
	_ = legacy.Close()

	// Reopening runs ensurePRStateColumns idempotently.
	migrated, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore(migrate) error = %v", err)
	}
	defer func() { _ = migrated.Close() }()

	u := "https://github.com/kubescape/repo1/pull/42"
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	runID, _ := migrated.StartRun(ctx, now)
	states, err := migrated.SyncOpenPRs(ctx, runID, now, map[string]PullRequestDetail{
		u: {URL: u, Repository: "kubescape/repo1", Author: "alice", CreatedAt: now, HeadRefOid: "abc1234", ReviewDecision: reviewChangesRequested},
	})
	if err != nil {
		t.Fatalf("SyncOpenPRs(migrated) error = %v", err)
	}
	if states[u].LastReReviewKey != "abc1234" || states[u].LastReReviewCompletedKey != "" || states[u].LastReReviewCIState != "" {
		t.Errorf("unexpected migrated state: %+v", states[u])
	}
	if err := migrated.SaveReReviewOutcome(ctx, u, "abc1234", "NONE", now); err != nil {
		t.Fatalf("SaveReReviewOutcome(migrated) error = %v", err)
	}
}
