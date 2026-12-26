package main

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestCachedGHClient_CachesAndInvalidates(t *testing.T) {
	ctx := t.Context()
	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	var projCalls, optsCalls, archOptCalls, labelCalls atomic.Int64
	var repoCalls, issuesCalls, boardCalls atomic.Int64
	var failUpdate, failLabel atomic.Bool

	inner := &MockGHClient{
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			projCalls.Add(1)
			return "proj-5", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			optsCalls.Add(1)
			return statusOptions(), nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			archOptCalls.Add(1)
			return "field-123", "option-archive", nil
		},
		EnsureRepoLabelFunc: func(ctx context.Context, repo, name, color, description string) (string, error) {
			labelCalls.Add(1)
			return "lbl-rebase", nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			if failUpdate.Load() {
				return errors.New("stale field")
			}
			return nil
		},
		AddLabelToPRFunc: func(ctx context.Context, prID, labelID string) error {
			if failLabel.Load() {
				return errors.New("stale label")
			}
			return nil
		},
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			repoCalls.Add(1)
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			issuesCalls.Add(1)
			return nil, nil, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			boardCalls.Add(1)
			return nil, nil
		},
	}

	now := time.Now().UTC()
	cached := NewCachedGHClient(inner, store)
	cached.now = func() time.Time { return now }

	// First calls hit inner and populate cache; second calls hit cache.
	for range 2 {
		if id, err := cached.GetProjectID(ctx, "kubescape", "5"); err != nil || id != "proj-5" {
			t.Fatalf("GetProjectID() = (%q, %v)", id, err)
		}
		if opts, err := cached.GetSingleSelectOptions(ctx, "kubescape", "5"); err != nil || len(opts) == 0 {
			t.Fatalf("GetSingleSelectOptions() = (%+v, %v)", opts, err)
		}
		if f, o, err := cached.GetToArchiveFieldOption(ctx, "kubescape", "5"); err != nil || f != "field-123" || o != "option-archive" {
			t.Fatalf("GetToArchiveFieldOption() = (%q, %q, %v)", f, o, err)
		}
		if lid, err := cached.EnsureRepoLabel(ctx, "kubescape/repo1", labelNeedsRebase, "ededed", "desc"); err != nil || lid != "lbl-rebase" {
			t.Fatalf("EnsureRepoLabel() = (%q, %v)", lid, err)
		}
		// Never-cached pass-throughs always hit inner.
		_, _ = cached.GetRepositories(ctx, "kubescape", 100)
		_, _, _ = cached.GetIssuesAndPulls(ctx, "kubescape/repo1", 100)
		_, _ = cached.GetProjectItemsWithState(ctx, "kubescape", "5", 100)
	}

	if projCalls.Load() != 1 || optsCalls.Load() != 1 || archOptCalls.Load() != 1 || labelCalls.Load() != 1 {
		t.Errorf("expected 1 cached call each, got proj=%d opts=%d arch=%d label=%d",
			projCalls.Load(), optsCalls.Load(), archOptCalls.Load(), labelCalls.Load())
	}
	if repoCalls.Load() != 2 || issuesCalls.Load() != 2 || boardCalls.Load() != 2 {
		t.Errorf("expected 2 uncached pass-through calls each, got repo=%d issues=%d board=%d",
			repoCalls.Load(), issuesCalls.Load(), boardCalls.Load())
	}

	// Mutation failures invalidate exact keys even from a fresh CachedGHClient reading SQLite.
	fresh := NewCachedGHClient(inner, store)
	if id, err := fresh.GetProjectID(ctx, "kubescape", "5"); err != nil || id != "proj-5" {
		t.Fatalf("fresh GetProjectID() = (%q, %v)", id, err)
	}
	if lid, err := fresh.EnsureRepoLabel(ctx, "kubescape/repo1", labelNeedsRebase, "ededed", "desc"); err != nil || lid != "lbl-rebase" {
		t.Fatalf("fresh EnsureRepoLabel() = (%q, %v)", lid, err)
	}
	if projCalls.Load() != 1 || labelCalls.Load() != 1 {
		t.Fatalf("expected fresh client to hit SQLite cache, got proj=%d label=%d", projCalls.Load(), labelCalls.Load())
	}

	failUpdate.Store(true)
	if err := fresh.UpdateProjectItemField(ctx, "proj-5", "item-1", "field-123", "opt"); err == nil {
		t.Fatal("expected error from UpdateProjectItemField")
	}
	failLabel.Store(true)
	if err := fresh.AddLabelToPR(ctx, "pr-1", "lbl-rebase"); err == nil {
		t.Fatal("expected error from AddLabelToPR")
	}

	_, _ = fresh.GetProjectID(ctx, "kubescape", "5")
	_, _ = fresh.GetSingleSelectOptions(ctx, "kubescape", "5")
	_, _, _ = fresh.GetToArchiveFieldOption(ctx, "kubescape", "5")
	_, _ = fresh.EnsureRepoLabel(ctx, "kubescape/repo1", labelNeedsRebase, "ededed", "desc")
	if projCalls.Load() != 2 || optsCalls.Load() != 2 || archOptCalls.Load() != 2 || labelCalls.Load() != 2 {
		t.Errorf("expected invalidation to refetch all 4 keys, got proj=%d opts=%d arch=%d label=%d",
			projCalls.Load(), optsCalls.Load(), archOptCalls.Load(), labelCalls.Load())
	}

	// Expired entry is refetched.
	_ = store.SetCache(ctx, projectIDCacheKey("kubescape", "5"), []byte(`"stale-proj"`), time.Now().UTC().Add(-2*ghProjectIDCacheTTL))
	if id, err := fresh.GetProjectID(ctx, "kubescape", "5"); err != nil || id != "proj-5" {
		t.Fatalf("expired GetProjectID() = (%q, %v)", id, err)
	}
	if projCalls.Load() != 3 {
		t.Errorf("expected expired cache to refetch (projCalls=3), got %d", projCalls.Load())
	}
}
