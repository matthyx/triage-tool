package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestRun(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	addedByProject := map[string]int{}

	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return []string{"https://github.com/kubescape/repo1/issues/1"}, []PullRequestDetail{
				{
					URL:            "https://github.com/kubescape/repo1/pull/1",
					Title:          "Stale PR (10 days)",
					Repository:     repo,
					IsDraft:        false,
					UpdatedAt:      time.Now().Add(-10 * 24 * time.Hour),
					ReviewDecision: "REVIEW_REQUIRED",
					CIState:        "SUCCESS",
				},
				{
					URL:            "https://github.com/kubescape/repo1/pull/2",
					Title:          "Stale PR (8 days)",
					Repository:     repo,
					IsDraft:        false,
					UpdatedAt:      time.Now().Add(-8 * 24 * time.Hour),
					ReviewDecision: "REVIEW_REQUIRED",
					CIState:        "SUCCESS",
				},
			}, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			return []ProjectItem{}, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return "content-123", nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			addedByProject[projectID]++
			return "item-" + contentID, nil
		},
		AddProjectItemFunc: func(ctx context.Context, owner, board, url string) error {
			return nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-123", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			return nil
		},
	}

	Run(ctx, mockClient, &MockMulticaClient{})

	if addedByProject["project-"+bugTrackingBoard] != 1 {
		t.Errorf("expected 1 added issue, got %d", addedByProject["project-"+bugTrackingBoard])
	}
	if addedByProject["project-"+prTrackingBoard] != 2 {
		t.Errorf("expected 2 added pulls, got %d", addedByProject["project-"+prTrackingBoard])
	}
}

func TestArchiveClosedItems(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var updates []fieldUpdate

	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, nil, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			switch board {
			case bugTrackingBoard:
				return []ProjectItem{
					{ID: "bug-1", URL: "https://github.com/kubescape/repo1/issues/1", Closed: true, InArchive: false},
					{ID: "bug-2", URL: "https://github.com/kubescape/repo1/issues/2", Closed: true, InArchive: true},
					{ID: "bug-3", URL: "https://github.com/kubescape/repo1/issues/3", Closed: false, InArchive: false},
				}, nil
			case prTrackingBoard:
				return []ProjectItem{
					{ID: "pr-1", URL: "https://github.com/kubescape/repo1/pull/1", Closed: true, InArchive: false},
					{ID: "pr-2", URL: "https://github.com/kubescape/repo1/pull/2", Closed: true, InArchive: true},
					{ID: "pr-3", URL: "https://github.com/kubescape/repo1/pull/3", Closed: false, InArchive: false},
				}, nil
			}
			return []ProjectItem{}, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return "content-123", nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			return "item-123", nil
		},
		AddProjectItemFunc: func(ctx context.Context, owner, board, url string) error {
			return nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-123", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			mu.Lock()
			defer mu.Unlock()
			updates = append(updates, fieldUpdate{projectID, itemID, fieldID, optionID})
			return nil
		},
	}

	Run(ctx, mockClient, &MockMulticaClient{})

	want := []fieldUpdate{
		{"project-" + bugTrackingBoard, "bug-1", "field-123", "option-123"},
		{"project-" + prTrackingBoard, "pr-1", "field-123", "option-123"},
	}
	if len(updates) != len(want) {
		t.Fatalf("expected %d field updates, got %d: %+v", len(want), len(updates), updates)
	}
	for _, w := range want {
		if !slices.Contains(updates, w) {
			t.Errorf("missing expected field update %+v, got %+v", w, updates)
		}
	}
}

func TestRunRoutesPRsByLastCommenter(t *testing.T) {
	ctx := t.Context()
	f := newRoutingFixture()

	out := captureOutput(t, func() { Run(ctx, f.client(), &MockMulticaClient{}) })

	want := []fieldUpdate{
		{"project-" + prTrackingBoard, "pr-1", "field-123", "option-waiting"},
		{"project-" + prTrackingBoard, "pr-2", "field-123", "option-needs"},
		{"project-" + prTrackingBoard, "pr-4", "field-123", "option-archive"},
		{"project-" + prTrackingBoard, "pr-7", "field-123", "option-waiting"},
		{"project-" + prTrackingBoard, "pr-8", "field-123", "option-waiting"},
		{"project-" + prTrackingBoard, "pr-9", "field-123", "option-waiting"},
		{"project-" + prTrackingBoard, "pr-10", "field-123", "option-waiting"},
	}
	got := f.recorded()
	if len(got) != len(want) {
		t.Fatalf("expected %d mutations, got %d: %+v", len(want), len(got), got)
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing expected mutation %+v, got %+v", w, got)
		}
	}

	if f.toArchiveCalls != 2 {
		t.Errorf("expected 2 GetToArchiveFieldOption call sites, got %d", f.toArchiveCalls)
	}
	if f.optionsCalls != 1 {
		t.Errorf("expected 1 GetSingleSelectOptions call site, got %d", f.optionsCalls)
	}
	if !strings.Contains(out, "routing: ") {
		t.Errorf("expected a routing summary line, got:\n%s", out)
	}
	// pr-6 sits in an unmanaged status and must be counted, not moved.
	if !strings.Contains(out, "1 skipped-unmanaged-status") {
		t.Errorf("expected 1 skipped-unmanaged-status in summary, got:\n%s", out)
	}
	// pr-3 is already in its target column.
	if !strings.Contains(out, "1 already-in-target") {
		t.Errorf("expected 1 already-in-target in summary, got:\n%s", out)
	}
}

func TestRunRoutingDryRun(t *testing.T) {
	t.Setenv("TRIAGE_ROUTING_DRY_RUN", "1")
	ctx := t.Context()
	f := newRoutingFixture()

	out := captureOutput(t, func() { Run(ctx, f.client(), &MockMulticaClient{}) })

	if routed := f.routingUpdates(); len(routed) != 0 {
		t.Errorf("dry run must issue no routing mutations, got %+v", routed)
	}
	// The flag deliberately scopes to routing only: archiving still writes.
	want := fieldUpdate{"project-" + prTrackingBoard, "pr-4", "field-123", "option-archive"}
	if got := f.recorded(); !slices.Contains(got, want) {
		t.Errorf("archive mutation for pr-4 must still fire under dry run, got %+v", got)
	}
	if !strings.Contains(out, `would move pr `+prURL(1)+` from "(none)" to "Waiting on Author"`) {
		t.Errorf("expected a would-move line naming the replaced status, got:\n%s", out)
	}
}

func TestRunRoutingDisabledOnMisconfiguredBoard(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(f *routingFixture)
		wantLog string
	}{
		{
			name: "missing Needs Reviewer option",
			mutate: func(f *routingFixture) {
				delete(f.options, statusNeedsReviewer)
			},
			wantLog: "routing disabled: board is missing",
		},
		{
			name: "routing options span multiple fields",
			mutate: func(f *routingFixture) {
				o := f.options[statusWaitingOnAuthor]
				o.FieldID = "field-999"
				f.options[statusWaitingOnAuthor] = o
			},
			wantLog: "routing options span multiple fields, disabling routing",
		},
		{
			name: "status field is not named Status",
			mutate: func(f *routingFixture) {
				for name, o := range f.options {
					o.FieldName = "Workflow State"
					f.options[name] = o
				}
			},
			wantLog: `status field is not named "Status", disabling routing`,
		},
		{
			name: "options query fails",
			mutate: func(f *routingFixture) {
				f.optionsErr = errors.New("boom")
			},
			wantLog: "routing disabled: boom",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newRoutingFixture()
			tc.mutate(f)

			out := captureOutput(t, func() { Run(t.Context(), f.client(), &MockMulticaClient{}) })

			if routed := f.routingUpdates(); len(routed) != 0 {
				t.Errorf("expected zero routing mutations, got %+v", routed)
			}
			if !strings.Contains(out, tc.wantLog) {
				t.Errorf("expected log %q, got:\n%s", tc.wantLog, out)
			}
		})
	}
}

func TestRunRoutesPRsBySignals(t *testing.T) {
	ctx := t.Context()
	f := newRoutingFixture()
	signalExtras(f)

	out := captureOutput(t, func() { Run(ctx, f.client(), &MockMulticaClient{}) })

	proj := "project-" + prTrackingBoard
	want := []fieldUpdate{
		// Base fixture.
		{proj, "pr-1", "field-123", "option-waiting"},
		{proj, "pr-2", "field-123", "option-needs"},
		{proj, "pr-4", "field-123", "option-archive"},
		{proj, "pr-7", "field-123", "option-waiting"},
		{proj, "pr-8", "field-123", "option-waiting"},
		{proj, "pr-9", "field-123", "option-waiting"},
		{proj, "pr-10", "field-123", "option-waiting"},
		// The six extras that produce a move.
		{proj, "pr-11", "field-123", "option-waiting"},
		{proj, "pr-12", "field-123", "option-needs"},
		{proj, "pr-13", "field-123", "option-waiting"},
		{proj, "pr-14", "field-123", "option-needs"},
		{proj, "pr-15", "field-123", "option-needs"},
		{proj, "pr-19", "field-123", "option-waiting"},
	}
	got := f.recorded()
	if len(got) != len(want) {
		t.Fatalf("expected %d mutations, got %d: %+v", len(want), len(got), got)
	}
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing expected mutation %+v, got %+v", w, got)
		}
	}
	// pr/16, pr/17 and pr/18 must never be written to.
	for _, id := range []string{"pr-16", "pr-17", "pr-18"} {
		for _, u := range got {
			if u.itemID == id {
				t.Errorf("%s must produce no mutation, got %+v", id, u)
			}
		}
	}

	wantLines := []string{
		`moved pr ` + prURL(11) + ` from "(none)" to "Waiting on Author" (merge-conflict)`,
		`moved pr ` + prURL(12) + ` from "(none)" to "Needs Reviewer" (last-commenter)`,
		`moved pr ` + prURL(13) + ` from "(none)" to "Waiting on Author" (changes-requested)`,
		`moved pr ` + prURL(19) + ` from "(none)" to "Waiting on Author" (changes-requested)`,
		"2 by-conflict",
		"2 by-changes-requested",
	}
	for _, w := range wantLines {
		if !strings.Contains(out, w) {
			t.Errorf("expected output to contain %q, got:\n%s", w, out)
		}
	}
	// The keeping line should never be printed.
	if strings.Contains(out, "keeping pr ") {
		t.Errorf("expected no keeping lines, got:\n%s", out)
	}
	// pr/16 produces no routing decision at all: no move line.
	// (It still appears in the console report section, which lists every PR
	// and is not part of the routing output.)
	for _, prefix := range []string{"moved pr ", "would move pr "} {
		if strings.Contains(out, prefix+prURL(16)) {
			t.Errorf("pr/16 must produce no %q line, got:\n%s", prefix, out)
		}
	}
	conflictLines := strings.Count(out, "(merge-conflict)")
	crLines := strings.Count(out, "(changes-requested)")
	if conflictLines != 1 {
		t.Errorf("expected 1 line carrying (merge-conflict), got %d:\n%s", conflictLines, out)
	}
	if crLines != 2 {
		t.Errorf("expected 2 lines carrying (changes-requested) to match by-changes-requested: 2, got %d:\n%s", crLines, out)
	}
	// pr/3, pr/17 and pr/18 are all already in target.
	if !strings.Contains(out, "3 already-in-target") {
		t.Errorf("expected 3 already-in-target in summary, got:\n%s", out)
	}
}

func TestRunRoutesApprovedAndDraftAndOwnPRs(t *testing.T) {
	ctx := t.Context()
	f := newRoutingFixture()

	out := captureOutput(t, func() { Run(ctx, f.client(), &MockMulticaClient{}) })

	proj := "project-" + prTrackingBoard
	// pr-7 (APPROVED) is routed to Waiting on Author
	// pr-8 (Draft) is routed to Waiting on Author
	// pr-9 (Author: matthyx, last speaker matthyx) is routed to Waiting on Author
	want := []fieldUpdate{
		{proj, "pr-7", "field-123", "option-waiting"},
		{proj, "pr-8", "field-123", "option-waiting"},
		{proj, "pr-9", "field-123", "option-waiting"},
	}
	got := f.recorded()
	for _, w := range want {
		if !slices.Contains(got, w) {
			t.Errorf("missing expected mutation %+v, got %+v", w, got)
		}
	}

	if !strings.Contains(out, `moved pr `+prURL(7)+` from "(none)" to "Waiting on Author" (last-commenter)`) {
		t.Errorf("expected pr/7 (approved) to be routed, got:\n%s", out)
	}
	if !strings.Contains(out, `moved pr `+prURL(8)+` from "(none)" to "Waiting on Author" (last-commenter)`) {
		t.Errorf("expected pr/8 (draft) to be routed, got:\n%s", out)
	}
	if !strings.Contains(out, `moved pr `+prURL(9)+` from "(none)" to "Waiting on Author" (last-commenter)`) {
		t.Errorf("expected pr/9 (own pr) to be routed to Waiting on Author, got:\n%s", out)
	}
}

func TestUntrackedPRRoutingAndMultica(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var multicaCreated []string
	var updates []fieldUpdate

	mockMultica := &MockMulticaClient{
		CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
			mu.Lock()
			defer mu.Unlock()
			multicaCreated = append(multicaCreated, fullURL)
			return multicaIssue{}, nil
		},
	}

	teamPRURL := "https://github.com/kubescape/node-agent/pull/936"
	externalPRURL := "https://github.com/kubescape/node-agent/pull/937"
	manualPRURL := "https://github.com/kubescape/node-agent/pull/938"

	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/node-agent"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, []PullRequestDetail{
				{
					URL:        teamPRURL,
					Title:      "Team PR",
					Repository: repo,
					Author:     "matthyx",
				},
				{
					URL:        externalPRURL,
					Title:      "External PR",
					Repository: repo,
					Author:     "external-user",
				},
				{
					URL:        manualPRURL,
					Title:      "Manual Review PR",
					Repository: repo,
					Author:     "external-user",
					Labels:     []Label{{Name: labelManualReview}},
				},
			}, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			return []ProjectItem{}, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return "content-" + url, nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			return "item-" + contentID, nil
		},
		AddProjectItemFunc: func(ctx context.Context, owner, board, url string) error {
			return nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			mu.Lock()
			defer mu.Unlock()
			updates = append(updates, fieldUpdate{projectID, itemID, fieldID, optionID})
			return nil
		},
	}

	out := captureOutput(t, func() { Run(ctx, mockClient, mockMultica) })

	// Check multica issue creation: only external PR without manual-review should trigger multica
	if slices.Contains(multicaCreated, teamPRURL) {
		t.Errorf("team PR %s should not have created a multica issue", teamPRURL)
	}
	if slices.Contains(multicaCreated, manualPRURL) {
		t.Errorf("manual-review PR %s should not have created a multica issue", manualPRURL)
	}
	if !slices.Contains(multicaCreated, externalPRURL) {
		t.Errorf("external PR %s should have created a multica issue", externalPRURL)
	}
	if !strings.Contains(out, "added pr "+manualPRURL) {
		t.Errorf("manual-review PR %s should still be added to the PR board, got:\n%s", manualPRURL, out)
	}

	// Check routing: team PR without conversation must produce no routing update
	if len(updates) != 0 {
		t.Errorf("expected no routing updates when conversation is empty, got %+v", updates)
	}
}

func TestRunBoardFetchError(t *testing.T) {
	ctx := t.Context()
	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, nil, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			return nil, errors.New("board query failed")
		},
	}

	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic on board fetch error, but did not panic")
		}
	}()

	Run(ctx, mockClient, &MockMulticaClient{})
}

func TestWorkerPoolSize(t *testing.T) {
	t.Run("default is within expected bounds", func(t *testing.T) {
		t.Setenv("TRIAGE_CONCURRENCY", "")
		size := workerPoolSize()
		if size < 1 || size > maxConcurrency {
			t.Errorf("workerPoolSize() = %d, want between 1 and %d", size, maxConcurrency)
		}
	})

	t.Run("overridden by TRIAGE_CONCURRENCY", func(t *testing.T) {
		t.Setenv("TRIAGE_CONCURRENCY", "4")
		if got := workerPoolSize(); got != 4 {
			t.Errorf("workerPoolSize() = %d, want 4", got)
		}
	})

	t.Run("invalid TRIAGE_CONCURRENCY falls back to default", func(t *testing.T) {
		t.Setenv("TRIAGE_CONCURRENCY", "invalid")
		size := workerPoolSize()
		if size < 1 || size > maxConcurrency {
			t.Errorf("workerPoolSize() = %d, want between 1 and %d", size, maxConcurrency)
		}

		t.Setenv("TRIAGE_CONCURRENCY", "-1")
		size = workerPoolSize()
		if size < 1 || size > maxConcurrency {
			t.Errorf("workerPoolSize() = %d, want between 1 and %d", size, maxConcurrency)
		}
	})
}

func TestRunEmptiesToArchiveColumns(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var archived []struct{ projectID, itemID string }

	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, nil, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			switch board {
			case bugTrackingBoard:
				return []ProjectItem{
					{ID: "bug-1", URL: "https://github.com/kubescape/repo1/issues/1", Closed: true, InArchive: false},
					{ID: "bug-2", URL: "https://github.com/kubescape/repo1/issues/2", Closed: true, InArchive: true, StatusName: statusToArchive},
					{ID: "bug-3", URL: "https://github.com/kubescape/repo1/issues/3", Closed: false, InArchive: false},
					{ID: "bug-open-in-archive", URL: "https://github.com/kubescape/repo1/issues/4", Closed: false, InArchive: true, StatusName: statusToArchive},
				}, nil
			case prTrackingBoard:
				return []ProjectItem{
					{ID: "pr-1", URL: "https://github.com/kubescape/repo1/pull/1", Closed: true, InArchive: false},
					{ID: "pr-3", URL: "https://github.com/kubescape/repo1/pull/3", Closed: false, InArchive: false},
				}, nil
			}
			return nil, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return "content-123", nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			return "item-123", nil
		},
		AddProjectItemFunc: func(ctx context.Context, owner, board, url string) error {
			return nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			return nil
		},
		GetToArchiveItemsFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			switch board {
			case bugTrackingBoard:
				return []ProjectItem{
					{ID: "bug-2", URL: "https://github.com/kubescape/repo1/issues/2", Closed: true, InArchive: true, StatusName: statusToArchive},
					{ID: "bug-old", URL: "https://github.com/kubescape/repo1/issues/99", Closed: true, InArchive: true, StatusName: statusToArchive},
				}, nil
			case prTrackingBoard:
				return []ProjectItem{
					{ID: "pr-old", URL: "https://github.com/kubescape/repo1/pull/99", Closed: true, InArchive: true, StatusName: statusToArchive},
				}, nil
			}
			return nil, nil
		},
		ArchiveProjectItemFunc: func(ctx context.Context, projectID, itemID string) error {
			mu.Lock()
			defer mu.Unlock()
			archived = append(archived, struct{ projectID, itemID string }{projectID, itemID})
			return nil
		},
	}

	out := captureOutput(t, func() { Run(ctx, mockClient, &MockMulticaClient{}) })

	wantArchived := []struct{ projectID, itemID string }{
		{"project-" + bugTrackingBoard, "bug-1"},
		{"project-" + bugTrackingBoard, "bug-2"},
		{"project-" + bugTrackingBoard, "bug-open-in-archive"},
		{"project-" + bugTrackingBoard, "bug-old"},
		{"project-" + prTrackingBoard, "pr-1"},
		{"project-" + prTrackingBoard, "pr-old"},
	}
	if len(archived) != len(wantArchived) {
		t.Fatalf("expected %d archived items, got %d: %+v", len(wantArchived), len(archived), archived)
	}
	for _, w := range wantArchived {
		if !slices.Contains(archived, w) {
			t.Errorf("missing expected archived item %+v, got %+v", w, archived)
		}
	}

	for _, unexpected := range []string{"bug-3", "pr-3"} {
		for _, got := range archived {
			if got.itemID == unexpected {
				t.Errorf("open item %s not in To Archive must not be archived", unexpected)
			}
		}
	}

	wantLines := []string{
		"archived issue https://github.com/kubescape/repo1/issues/1",
		"archived issue https://github.com/kubescape/repo1/issues/99",
		"archived pr https://github.com/kubescape/repo1/pull/1",
		"archived pr https://github.com/kubescape/repo1/pull/99",
		"archived: 4 issues, 2 prs",
	}
	for _, line := range wantLines {
		if !strings.Contains(out, line) {
			t.Errorf("expected output to contain %q, got:\n%s", line, out)
		}
	}
}

func TestEmptyToArchiveColumns_ErrorHandling(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var archived []string

	mockClient := &MockGHClient{
		GetToArchiveItemsFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			if board == bugTrackingBoard {
				return nil, errors.New("fetch failed")
			}
			return []ProjectItem{
				{ID: "pr-fail", URL: "https://github.com/kubescape/repo1/pull/10", Closed: true, InArchive: true},
				{ID: "pr-ok", URL: "https://github.com/kubescape/repo1/pull/11", Closed: true, InArchive: true},
			}, nil
		},
		ArchiveProjectItemFunc: func(ctx context.Context, projectID, itemID string) error {
			if itemID == "pr-fail" {
				return errors.New("archive failed")
			}
			mu.Lock()
			defer mu.Unlock()
			archived = append(archived, itemID)
			return nil
		},
	}

	bugItems := []ProjectItem{
		{ID: "bug-known", URL: "https://github.com/kubescape/repo1/issues/1", Closed: false, InArchive: true},
	}
	movedBugItems := []ProjectItem{
		{ID: "bug-moved", URL: "https://github.com/kubescape/repo1/issues/2", Closed: true},
	}

	out := captureOutput(t, func() {
		emptyToArchiveColumns(ctx, mockClient, "project-4", "project-5", bugItems, nil, movedBugItems, nil, 100)
	})

	for _, id := range []string{"bug-known", "bug-moved", "pr-ok"} {
		if !slices.Contains(archived, id) {
			t.Errorf("expected %s to be archived, got %+v", id, archived)
		}
	}
	if slices.Contains(archived, "pr-fail") {
		t.Errorf("failed item pr-fail should not be recorded as archived")
	}

	wantSubstrings := []string{
		fmt.Sprintf("error fetching To Archive items for board %s: fetch failed", bugTrackingBoard),
		"error archiving pr https://github.com/kubescape/repo1/pull/10 archive failed",
		"archived: 2 issues, 1 prs",
	}
	for _, s := range wantSubstrings {
		if !strings.Contains(out, s) {
			t.Errorf("expected output to contain %q, got:\n%s", s, out)
		}
	}
}

func TestArchiveClosedItems_MoveFailureNotArchived(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var archived []string

	mockClient := &MockGHClient{
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			if itemID == "bug-fail" {
				return errors.New("move failed")
			}
			return nil
		},
		ArchiveProjectItemFunc: func(ctx context.Context, projectID, itemID string) error {
			mu.Lock()
			defer mu.Unlock()
			archived = append(archived, itemID)
			return nil
		},
	}

	bugItems := []ProjectItem{
		{ID: "bug-fail", URL: "https://github.com/kubescape/repo1/issues/1", Closed: true, InArchive: false},
		{ID: "bug-ok", URL: "https://github.com/kubescape/repo1/issues/2", Closed: true, InArchive: false},
	}

	out := captureOutput(t, func() {
		movedBugs, movedPRs := archiveClosedItems(ctx, mockClient, "project-4", "project-5", bugItems, nil)
		emptyToArchiveColumns(ctx, mockClient, "project-4", "project-5", bugItems, nil, movedBugs, movedPRs, 100)
	})

	if !slices.Equal(archived, []string{"bug-ok"}) {
		t.Errorf("expected only [bug-ok] to be archived, got %+v", archived)
	}
	if !strings.Contains(out, "error moving issue to archive https://github.com/kubescape/repo1/issues/1 move failed") {
		t.Errorf("expected move error log, got:\n%s", out)
	}
	if !strings.Contains(out, "archived: 1 issues, 0 prs") {
		t.Errorf("expected summary 'archived: 1 issues, 0 prs', got:\n%s", out)
	}
}

func TestTriggerReReviews(t *testing.T) {
	base := signalBase
	oldSHA := "aaaaaaa111111111111111111111111111111111"
	newSHA1 := "bbbbbbb111111111111111111111111111111111"
	newSHA2 := "ccccccc222222222222222222222222222222222"
	newSHA3 := "ddddddd333333333333333333333333333333333"
	newSHA4 := "eeeeeee444444444444444444444444444444444"
	newSHA5 := "fffffff555555555555555555555555555555555"
	newSHA6 := "1234567890abcdef1234567890abcdef12345678"
	newSHA7 := "9999999777777777777777777777777777777777"
	newSHA8 := "8888888888888888888888888888888888888888"
	bodyEditSHA := "de265a750e6f51f6b580774a7d20d9cf362b5e35"
	commentCheckedSHA := "ab12cd34ef567890ab12cd34ef567890ab12cd34"
	combinedSHA := "0d134f44b4b493626926ec5333981e638a464fa3"
	editAt := base.Add(2 * time.Hour)
	commentAt := base.Add(3 * time.Hour)
	combinedCommentAt := base.Add(4 * time.Hour)
	bodyEditKey := bodyEditSHA + "@" + editAt.UTC().Format(time.RFC3339)
	commentCheckedKey := commentCheckedSHA + "@" + commentAt.UTC().Format(time.RFC3339)
	combinedKey := combinedSHA + "@" + combinedCommentAt.UTC().Format(time.RFC3339)

	mockMultica := func(onAdd func(issueID, content, key string), onMeta func(issueID, key, val string), onRuns, onComments func(string)) *MockMulticaClient {
		issuesByTitle := map[string][]multicaIssue{
			"repo1 1":  {{ID: "iss-1", Identifier: "KUB-1", Title: "repo1 1", Status: "in_review"}},
			"repo1 2":  {{ID: "iss-2", Identifier: "KUB-2", Title: "repo1 2", Status: "done"}},
			"repo1 3":  {{ID: "iss-3", Identifier: "KUB-3", Title: "repo1 3", Status: "in_review", Metadata: map[string]any{multicaReReviewMetaKey: newSHA3}}},
			"repo1 4":  {{ID: "iss-4", Identifier: "KUB-4", Title: "repo1 4", Status: "in_review"}},
			"repo1 5":  {{ID: "iss-5", Identifier: "KUB-5", Title: "repo1 5", Status: "in_review"}},
			"repo1 6":  {{ID: "iss-6", Identifier: "KUB-6", Title: "repo1 6", Status: "in_progress"}},
			"repo1 7":  {{ID: "iss-7", Identifier: "KUB-7", Title: "repo1 7", Status: "todo"}},
			"repo1 8":  {{ID: "iss-8", Identifier: "KUB-8", Title: "repo1 8", Status: "backlog"}},
			"repo1 14": {{ID: "iss-14", Identifier: "KUB-14", Title: "repo1 14", Status: "in_review"}},
			"repo1 15": {{ID: "iss-15", Identifier: "KUB-15", Title: "repo1 15", Status: "in_review"}},
			"repo1 16": {{ID: "iss-16", Identifier: "KUB-16", Title: "repo1 16", Status: "in_review"}},
		}
		issuesByID := map[string]multicaIssue{}
		for _, list := range issuesByTitle {
			for _, iss := range list {
				issuesByID[iss.ID] = iss
			}
		}

		return &MockMulticaClient{
			SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
				// Mirror real `multica issue search`, which omits persisted metadata.
				var stripped []multicaIssue
				for _, iss := range issuesByTitle[query] {
					iss.Metadata = map[string]any{}
					stripped = append(stripped, iss)
				}
				return stripped, nil
			},
			GetIssueFunc: func(ctx context.Context, issueID string) (multicaIssue, error) {
				return issuesByID[issueID], nil
			},
			HasActiveRunsFunc: func(ctx context.Context, issueID string) (bool, error) {
				if onRuns != nil {
					onRuns(issueID)
				}
				return issueID == "iss-4", nil
			},
			ListCommentsFunc: func(ctx context.Context, issueID string) ([]multicaComment, error) {
				if onComments != nil {
					onComments(issueID)
				}
				switch issueID {
				case "iss-5":
					return []multicaComment{{AuthorType: "agent", Content: "Rechecked at `" + newSHA5[:8] + "`"}}, nil
				case "iss-14":
					// Older agent comment mentioning bodyEditSHA must NOT suppress description-edited re-review.
					return []multicaComment{{AuthorType: "agent", Content: "Reviewed at `" + bodyEditSHA[:8] + "`", CreatedAt: base.Add(time.Minute)}}, nil
				case "iss-15":
					// Newer agent comment after commentAt DOES count as already checked and backfills metadata.
					return []multicaComment{{AuthorType: "agent", Content: "Re-reviewed author response.", CreatedAt: commentAt.Add(time.Minute)}}, nil
				case "iss-16":
					// #6623 case: agent rechecked combinedSHA BEFORE author commented at combinedCommentAt.
					return []multicaComment{{AuthorType: "agent", Content: "Rechecked at `" + combinedSHA + "`", CreatedAt: combinedCommentAt.Add(-7 * time.Minute)}}, nil
				}
				return nil, nil
			},
			AddCommentFunc: func(ctx context.Context, issueID, content, idempotencyKey string) error {
				if onAdd != nil {
					onAdd(issueID, content, idempotencyKey)
				}
				return nil
			},
			SetMetadataFunc: func(ctx context.Context, issueID, key, value string) error {
				if onMeta != nil {
					onMeta(issueID, key, value)
				}
				return nil
			},
		}
	}

	makePR := func(n int, headSHA string) PullRequestDetail {
		return PullRequestDetail{
			URL:        prURL(n),
			Author:     "external",
			HeadRefOid: headSHA,
			Conversation: []CommentEvent{
				{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA},
			},
		}
	}

	allPRs := map[string]PullRequestDetail{
		prURL(1):  makePR(1, newSHA1), // in_review -> comment
		prURL(2):  makePR(2, newSHA2), // done -> still comment
		prURL(3):  makePR(3, newSHA3), // metadata matches -> skip before runs/comments
		prURL(4):  makePR(4, newSHA4), // active run -> skip
		prURL(5):  makePR(5, newSHA5), // agent comment mentions SHA -> skip + backfill metadata
		prURL(6):  makePR(6, newSHA6), // in_progress -> skipped-status
		prURL(7):  makePR(7, newSHA7), // todo -> skipped-status
		prURL(8):  makePR(8, newSHA8), // backlog -> skipped-status
		prURL(9):  makePR(9, newSHA1), // no ticket -> no-ticket
		prURL(10): makePR(10, newSHA1), // newly added -> excluded
		prURL(11): makePR(11, newSHA1), // in To Archive -> excluded
		prURL(12): func() PullRequestDetail {
			p := makePR(12, newSHA1)
			p.Labels = []Label{{Name: labelManualReview}}
			return p
		}(), // new commit + manual-review -> skipped-label
		prURL(13): func() PullRequestDetail {
			p := makePR(13, oldSHA)
			p.Labels = []Label{{Name: labelManualReview}}
			return p
		}(), // same commit + manual-review -> not counted in skipped-label
		prURL(14): PullRequestDetail{
			URL:                  prURL(14),
			Author:               "external",
			HeadRefOid:           bodyEditSHA,
			LastAuthorBodyEditAt: editAt,
			Conversation: []CommentEvent{
				{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: bodyEditSHA},
			},
		}, // same commit + body edit after review -> comment with <sha>@<ts>
		prURL(15): PullRequestDetail{
			URL:        prURL(15),
			Author:     "external",
			HeadRefOid: commentCheckedSHA,
			Conversation: []CommentEvent{
				{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: commentCheckedSHA},
				{Login: "external", At: commentAt},
			},
		}, // same commit + author comment, already has agent comment after commentAt -> already-requested + backfill
		prURL(16): PullRequestDetail{
			URL:        prURL(16),
			Author:     "external",
			HeadRefOid: combinedSHA,
			Conversation: []CommentEvent{
				{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA},
				{Login: "external", At: combinedCommentAt},
			},
		}, // #6623: new commit already mentioned before combinedCommentAt, then author commented -> comment
	}
	prItems := []ProjectItem{
		{ID: "item-11", URL: prURL(11), StatusName: statusToArchive},
	}
	newlyAdded := []string{prURL(10)}

	t.Run("live mode triggers comments and backfills metadata even with routing dry run", func(t *testing.T) {
		t.Setenv("TRIAGE_ROUTING_DRY_RUN", "1")
		t.Setenv(multicaReReviewDryRunEnv, "")

		var mu sync.Mutex
		added := map[string]string{}
		metas := map[string]string{}
		var checkedRuns, checkedComments []string

		mc := mockMultica(
			func(issueID, content, key string) {
				mu.Lock()
				defer mu.Unlock()
				if content != multicaReReviewComment {
					t.Errorf("unexpected comment content %q", content)
				}
				added[issueID] = key
			},
			func(issueID, key, val string) {
				mu.Lock()
				defer mu.Unlock()
				if key != multicaReReviewMetaKey {
					t.Errorf("unexpected metadata key %q", key)
				}
				metas[issueID] = val
			},
			func(issueID string) {
				mu.Lock()
				defer mu.Unlock()
				checkedRuns = append(checkedRuns, issueID)
			},
			func(issueID string) {
				mu.Lock()
				defer mu.Unlock()
				checkedComments = append(checkedComments, issueID)
			},
		)

		out := captureOutput(t, func() {
			triggerReReviews(t.Context(), mc, nil, 0, nil, allPRs, prItems, newlyAdded)
		})

		wantAdded := map[string]string{
			"iss-1":  "triage-rereview-" + newSHA1,
			"iss-2":  "triage-rereview-" + newSHA2,
			"iss-6":  "triage-rereview-" + newSHA6,
			"iss-14": "triage-rereview-" + bodyEditKey,
			"iss-16": "triage-rereview-" + combinedKey,
		}
		if len(added) != len(wantAdded) || added["iss-1"] != wantAdded["iss-1"] || added["iss-2"] != wantAdded["iss-2"] || added["iss-6"] != wantAdded["iss-6"] || added["iss-14"] != wantAdded["iss-14"] || added["iss-16"] != wantAdded["iss-16"] {
			t.Errorf("added comments = %+v, want %+v", added, wantAdded)
		}

		wantMetas := map[string]string{
			"iss-1":  newSHA1,
			"iss-2":  newSHA2,
			"iss-5":  newSHA5, // backfilled
			"iss-6":  newSHA6, // idle in_progress is now eligible
			"iss-14": bodyEditKey,
			"iss-15": commentCheckedKey, // backfilled
			"iss-16": combinedKey,
		}
		if len(metas) != len(wantMetas) || metas["iss-1"] != wantMetas["iss-1"] || metas["iss-2"] != wantMetas["iss-2"] || metas["iss-5"] != wantMetas["iss-5"] || metas["iss-6"] != wantMetas["iss-6"] || metas["iss-14"] != wantMetas["iss-14"] || metas["iss-15"] != wantMetas["iss-15"] || metas["iss-16"] != wantMetas["iss-16"] {
			t.Errorf("metadata writes = %+v, want %+v", metas, wantMetas)
		}

		// Without stored LastReReviewCompletedKey, iss-3 checks runs/comments to confirm completion.
		if !slices.Contains(checkedRuns, "iss-3") || !slices.Contains(checkedComments, "iss-3") {
			t.Errorf("iss-3 without stored completion must check runs/comments, got runs=%v comments=%v", checkedRuns, checkedComments)
		}

		wantSummary := "rereview: 12 candidates, 5 commented, 3 already-requested, 1 active-run, 1 no-ticket, 2 skipped-status, 0 errors"
		if !strings.Contains(out, wantSummary) {
			t.Errorf("expected summary %q in output:\n%s", wantSummary, out)
		}
		if !strings.Contains(out, `commented "check again" on multica issue KUB-1 for pr `+prURL(1)) {
			t.Errorf("expected log for KUB-1, got:\n%s", out)
		}
		if !strings.Contains(out, `commented "check again" on multica issue KUB-2 for pr `+prURL(2)) {
			t.Errorf("expected log for done ticket KUB-2, got:\n%s", out)
		}
		if !strings.Contains(out, `commented "check again" on multica issue KUB-6 for pr `+prURL(6)) {
			t.Errorf("expected log for idle in_progress ticket KUB-6, got:\n%s", out)
		}
		if !strings.Contains(out, `commented "check again" on multica issue KUB-14 for pr `+prURL(14)) {
			t.Errorf("expected log for description-edited PR KUB-14, got:\n%s", out)
		}
		if !strings.Contains(out, `commented "check again" on multica issue KUB-16 for pr `+prURL(16)) {
			t.Errorf("expected log for combined PR KUB-16, got:\n%s", out)
		}

		// Fast path: when stored LastReReviewCompletedKey matches trigger.Key, iss-3 skips Multica completely.
		checkedRuns = nil
		checkedComments = nil
		storedCompleted := map[string]StoredPRState{
			prURL(3): {PRURL: prURL(3), LastReReviewCompletedKey: newSHA3},
		}
		_, _, completed := triggerReReviews(t.Context(), mc, nil, 0, storedCompleted, allPRs, prItems, newlyAdded)
		if slices.Contains(checkedRuns, "iss-3") || slices.Contains(checkedComments, "iss-3") {
			t.Errorf("iss-3 with matching LastReReviewCompletedKey must skip runs/comments, got runs=%v comments=%v", checkedRuns, checkedComments)
		}
		if completed[prURL(3)] != newSHA3 {
			t.Errorf("expected completed[%s]=%s, got %+v", prURL(3), newSHA3, completed)
		}
	})

	t.Run("TRIAGE_REREVIEW_DRY_RUN prevents all writes including backfill", func(t *testing.T) {
		t.Setenv(multicaReReviewDryRunEnv, "1")

		var writes int
		mc := mockMultica(
			func(issueID, content, key string) { writes++ },
			func(issueID, key, val string) { writes++ },
			nil,
			nil,
		)

		out := captureOutput(t, func() {
			triggerReReviews(t.Context(), mc, nil, 0, nil, allPRs, prItems, newlyAdded)
		})

		if writes != 0 {
			t.Errorf("expected 0 writes in dry run, got %d", writes)
		}
		wantSummary := "rereview: 12 candidates, 5 would-comment, 3 already-requested, 1 active-run, 1 no-ticket, 2 skipped-status, 0 errors"
		if !strings.Contains(out, wantSummary) {
			t.Errorf("expected dry-run summary %q in output:\n%s", wantSummary, out)
		}
		if !strings.Contains(out, `would comment "check again" on multica issue KUB-1 for pr `+prURL(1)) {
			t.Errorf("expected would-comment log for KUB-1, got:\n%s", out)
		}
	})

	t.Run("Run excludes newly added untracked PRs from re-review", func(t *testing.T) {
		t.Setenv(multicaReReviewDryRunEnv, "")

		var created []string
		var commented []string
		mc := mockMultica(
			func(issueID, content, key string) { commented = append(commented, issueID) },
			nil,
			nil,
			nil,
		)
		mc.CreateIssueFunc = func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
			created = append(created, fullURL)
			return multicaIssue{}, nil
		}

		trackedPR := makePR(1, newSHA1)
		untrackedPR := makePR(2, newSHA2) // already has an older team review on GitHub, but wasn't on the board yet

		mockClient := &MockGHClient{
			GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
				return []string{"kubescape/repo1"}, nil
			},
			GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
				return nil, []PullRequestDetail{trackedPR, untrackedPR}, nil
			},
			GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
				if board == prTrackingBoard {
					return []ProjectItem{{ID: "item-1", URL: prURL(1)}}, nil
				}
				return nil, nil
			},
			GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
				return "project-" + board, nil
			},
			GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
				return "content-123", nil
			},
			AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
				return "item-new", nil
			},
			AddProjectItemFunc: func(ctx context.Context, owner, board, url string) error {
				return nil
			},
			GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
				return "field-123", "option-archive", nil
			},
			GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
				return statusOptions(), nil
			},
			UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
				return nil
			},
		}

		Run(t.Context(), mockClient, mc)

		if !slices.Equal(created, []string{prURL(2)}) {
			t.Errorf("created multica issues = %v, want [%s]", created, prURL(2))
		}
		if !slices.Equal(commented, []string{"iss-1"}) {
			t.Errorf("re-review commented issues = %v, want [iss-1]", commented)
		}
	})
}

func TestUntrackedDraftAndConflictingPRsDeferred(t *testing.T) {
	ctx := t.Context()
	var mu sync.Mutex
	var addedPRs []string
	var createdMultica []string
	var commentedPRs []string
	var labeledPRs []string

	readyURL := "https://github.com/kubescape/repo1/pull/1"
	draftURL := "https://github.com/kubescape/repo1/pull/2"
	conflictURL := "https://github.com/kubescape/repo1/pull/3"

	mockClient := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, []PullRequestDetail{
				{ID: "id-1", URL: readyURL, Author: "alice", CreatedAt: signalBase},
				{ID: "id-2", URL: draftURL, Author: "alice", CreatedAt: signalBase.Add(time.Hour), IsDraft: true},
				{ID: "id-3", URL: conflictURL, Author: "alice", CreatedAt: signalBase.Add(2 * time.Hour), Mergeable: mergeableConflicting},
			}, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			return nil, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return url, nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			addedPRs = append(addedPRs, contentID)
			return "item-" + contentID, nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		AddLabelToPRFunc: func(ctx context.Context, prID, labelID string) error {
			mu.Lock()
			defer mu.Unlock()
			labeledPRs = append(labeledPRs, prID)
			return nil
		},
		AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
			mu.Lock()
			defer mu.Unlock()
			commentedPRs = append(commentedPRs, prID)
			return nil
		},
	}

	mockMultica := &MockMulticaClient{
		CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
			mu.Lock()
			defer mu.Unlock()
			createdMultica = append(createdMultica, fullURL)
			return multicaIssue{}, nil
		},
	}

	out := captureOutput(t, func() { Run(ctx, mockClient, mockMultica) })

	if !slices.Equal(addedPRs, []string{readyURL}) {
		t.Errorf("added PRs = %v, want [%s]", addedPRs, readyURL)
	}
	if !slices.Equal(createdMultica, []string{readyURL}) {
		t.Errorf("created multica tickets = %v, want [%s]", createdMultica, readyURL)
	}
	if len(commentedPRs) != 0 {
		t.Errorf("expected no PR-limit comments, got %v", commentedPRs)
	}
	if !slices.Equal(labeledPRs, []string{"id-3"}) {
		t.Errorf("conflicting PR should still receive needs-rebase label, got %v", labeledPRs)
	}
	if !strings.Contains(out, "deferred untracked pulls (draft/conflicting): 2") {
		t.Errorf("expected deferred untracked pulls log, got:\n%s", out)
	}
}

func TestSyncMulticaTickets(t *testing.T) {
	base := signalBase
	makePR := func(repo string, num int, author string, offset time.Duration) PullRequestDetail {
		u := fmt.Sprintf("https://github.com/kubescape/%s/pull/%d", repo, num)
		return PullRequestDetail{
			ID:        fmt.Sprintf("id-%s-%d", repo, num),
			URL:       u,
			Author:    author,
			CreatedAt: base.Add(offset),
		}
	}

	t.Run("caps contributor at oldest 5 across repos and comments on excess", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "")
		allPRs := map[string]PullRequestDetail{}
		var newItems []ProjectItem
		for i := range 7 {
			repo := "repo-a"
			if i%2 == 1 {
				repo = "repo-b"
			}
			pr := makePR(repo, i+1, "alice", time.Duration(i)*time.Hour)
			allPRs[pr.URL] = pr
			newItems = append(newItems, ProjectItem{ID: fmt.Sprintf("item-%d", i+1), URL: pr.URL})
		}

		// Bots with >5 open PRs must not be capped.
		for i := range 6 {
			pr := makePR("repo-bot", i+1, "dependabot[bot]", time.Duration(i)*time.Hour)
			allPRs[pr.URL] = pr
			newItems = append(newItems, ProjectItem{ID: fmt.Sprintf("bot-%d", i+1), URL: pr.URL})
		}

		var mu sync.Mutex
		var created []string
		comments := map[string]string{}

		gh := &MockGHClient{
			AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
				mu.Lock()
				defer mu.Unlock()
				comments[prID] = body
				return nil
			},
		}
		mc := &MockMulticaClient{
			CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
				mu.Lock()
				defer mu.Unlock()
				created = append(created, fullURL)
				return multicaIssue{}, nil
			},
		}

		out := captureOutput(t, func() {
			res := syncMulticaTickets(t.Context(), gh, mc, nil, 0, nil, allPRs, newItems, newItems)
			gotCreated := res.CreatedURLs
			slices.Sort(gotCreated)
			slices.Sort(created)
			if !slices.Equal(gotCreated, created) {
				t.Errorf("returned createdURLs = %v, want %v", gotCreated, created)
			}
		})

		// Alice PRs 1..5 created, 6..7 commented. All 6 bot PRs created.
		for i := range 5 {
			repo := "repo-a"
			if i%2 == 1 {
				repo = "repo-b"
			}
			want := fmt.Sprintf("https://github.com/kubescape/%s/pull/%d", repo, i+1)
			if !slices.Contains(created, want) {
				t.Errorf("expected ticket created for %s, got %v", want, created)
			}
		}
		for _, held := range []string{"id-repo-b-6", "id-repo-a-7"} {
			body, ok := comments[held]
			if !ok {
				t.Errorf("expected pr-limit comment on %s, got %v", held, comments)
				continue
			}
			if !strings.Contains(body, prLimitCommentMarker) || !strings.Contains(body, "**7 open pull requests**") {
				t.Errorf("unexpected comment body on %s:\n%s", held, body)
			}
		}
		if len(comments) != 2 {
			t.Errorf("expected exactly 2 pr-limit comments, got %d: %v", len(comments), comments)
		}
		if len(created) != 11 {
			t.Errorf("expected 11 created tickets (5 alice + 6 bot), got %d: %v", len(created), created)
		}
		if !strings.Contains(out, "multica: 11 created, 0 promoted, 2 held-limit (2 commented, 0 already-commented), 0 already-ticketed, 0 errors") {
			t.Errorf("unexpected summary:\n%s", out)
		}
	})

	t.Run("does not duplicate comments while still over cap", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "")
		allPRs := map[string]PullRequestDetail{}
		var prItems []ProjectItem
		for i := range 6 {
			pr := makePR("repo1", i+1, "alice", time.Duration(i)*time.Hour)
			if i == 5 {
				pr.HasPRLimitComment = true
			}
			allPRs[pr.URL] = pr
			prItems = append(prItems, ProjectItem{ID: fmt.Sprintf("item-%d", i+1), URL: pr.URL})
		}

		var commentCalls, searchCalls, createCalls atomic.Int64
		gh := &MockGHClient{
			AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
				commentCalls.Add(1)
				return nil
			},
		}
		mc := &MockMulticaClient{
			SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
				searchCalls.Add(1)
				return nil, nil
			},
			CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
				createCalls.Add(1)
				return multicaIssue{}, nil
			},
		}

		out := captureOutput(t, func() {
			syncMulticaTickets(t.Context(), gh, mc, nil, 0, nil, allPRs, prItems, nil)
		})
		if commentCalls.Load() != 0 || searchCalls.Load() != 0 || createCalls.Load() != 0 {
			t.Errorf("expected zero calls, got comment=%d search=%d create=%d", commentCalls.Load(), searchCalls.Load(), createCalls.Load())
		}
		if !strings.Contains(out, "1 held-limit (0 commented, 1 already-commented)") {
			t.Errorf("unexpected summary:\n%s", out)
		}
	})

	t.Run("promotes held PRs when back in top 5 and ignores untracked/unmarked/reviewed PRs", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "")
		promotePR := makePR("repo1", 1, "alice", 0)
		promotePR.HasPRLimitComment = true

		alreadyTicketedPR := makePR("repo1", 2, "alice", time.Hour)
		alreadyTicketedPR.HasPRLimitComment = true

		reviewedPR := makePR("repo1", 3, "alice", 2*time.Hour)
		reviewedPR.HasPRLimitComment = true
		reviewedPR.Conversation = []CommentEvent{{Login: "matthyx", At: base, State: reviewApproved, CommitOID: "abc"}}

		// Pre-existing tracked PR without pr-limit marker must be untouched.
		oldTrackedPR := makePR("repo1", 4, "alice", 3*time.Hour)

		allPRs := map[string]PullRequestDetail{
			promotePR.URL:         promotePR,
			alreadyTicketedPR.URL: alreadyTicketedPR,
			reviewedPR.URL:        reviewedPR,
			oldTrackedPR.URL:      oldTrackedPR,
		}
		prItems := []ProjectItem{
			{ID: "i1", URL: promotePR.URL},
			{ID: "i2", URL: alreadyTicketedPR.URL},
			{ID: "i3", URL: reviewedPR.URL},
			{ID: "i4", URL: oldTrackedPR.URL},
		}

		var mu sync.Mutex
		var created []string
		var searched []string
		mc := &MockMulticaClient{
			SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
				mu.Lock()
				searched = append(searched, query)
				mu.Unlock()
				if query == "repo1 2" {
					return []multicaIssue{{ID: "iss-2", Title: "repo1 2", Status: "in_review"}}, nil
				}
				return nil, nil
			},
			CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
				mu.Lock()
				defer mu.Unlock()
				created = append(created, fullURL)
				return multicaIssue{}, nil
			},
		}

		var gotCreated []string
		out := captureOutput(t, func() {
			res := syncMulticaTickets(t.Context(), &MockGHClient{}, mc, nil, 0, nil, allPRs, prItems, nil)
			gotCreated = res.CreatedURLs
		})

		if !slices.Equal(created, []string{promotePR.URL}) || !slices.Equal(gotCreated, []string{promotePR.URL}) {
			t.Errorf("created=%v gotCreated=%v, want [%s]", created, gotCreated, promotePR.URL)
		}
		slices.Sort(searched)
		if !slices.Equal(searched, []string{"repo1 1", "repo1 2"}) {
			t.Errorf("searched = %v, want [repo1 1 repo1 2]", searched)
		}
		if !strings.Contains(out, "multica: 0 created, 1 promoted, 0 held-limit (0 commented, 0 already-commented), 1 already-ticketed, 0 errors") {
			t.Errorf("unexpected summary:\n%s", out)
		}
	})

	t.Run("dry run logs without creating tickets or posting comments", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "1")
		allPRs := map[string]PullRequestDetail{}
		var prItems []ProjectItem
		var newItems []ProjectItem
		for i := range 6 {
			pr := makePR("repo1", i+1, "alice", time.Duration(i)*time.Hour)
			allPRs[pr.URL] = pr
			item := ProjectItem{ID: fmt.Sprintf("i-%d", i+1), URL: pr.URL}
			prItems = append(prItems, item)
			newItems = append(newItems, item)
		}
		promotePR := makePR("repo1", 10, "bob", 0)
		promotePR.HasPRLimitComment = true
		allPRs[promotePR.URL] = promotePR
		prItems = append(prItems, ProjectItem{ID: "i-10", URL: promotePR.URL})

		var writes atomic.Int64
		gh := &MockGHClient{
			AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
				writes.Add(1)
				return nil
			},
		}
		mc := &MockMulticaClient{
			CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
				writes.Add(1)
				return multicaIssue{}, nil
			},
		}

		out := captureOutput(t, func() {
			res := syncMulticaTickets(t.Context(), gh, mc, nil, 0, nil, allPRs, prItems, newItems)
			if len(res.CreatedURLs) != 0 {
				t.Errorf("dry run must return no created URLs, got %v", res.CreatedURLs)
			}
		})
		if writes.Load() != 0 {
			t.Errorf("expected 0 writes in dry run, got %d", writes.Load())
		}
		if !strings.Contains(out, "multica: 5 would-create, 1 would-promote, 1 held-limit (1 would-comment, 0 already-commented), 0 already-ticketed, 0 errors") {
			t.Errorf("unexpected dry-run summary:\n%s", out)
		}
	})

	t.Run("held PR at rank < 5 does not promote while author total > 5 (KUB-6285)", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "")
		allPRs := map[string]PullRequestDetail{}
		var prItems []ProjectItem
		for i := range 7 {
			pr := makePR("repo1", i+1, "flooder", time.Duration(i)*time.Hour)
			if i == 4 {
				// Rank 4 (< 5) with prior limit comment, mirroring helm-charts#1129.
				pr.HasPRLimitComment = true
			}
			allPRs[pr.URL] = pr
			prItems = append(prItems, ProjectItem{ID: fmt.Sprintf("i-%d", i+1), URL: pr.URL})
		}

		var searchCalls, createCalls atomic.Int64
		mc := &MockMulticaClient{
			SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
				searchCalls.Add(1)
				return nil, nil
			},
			CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
				createCalls.Add(1)
				return multicaIssue{}, nil
			},
		}

		out := captureOutput(t, func() {
			res := syncMulticaTickets(t.Context(), &MockGHClient{}, mc, nil, 0, nil, allPRs, prItems, nil)
			if res.Promoted != 0 || res.Held != 1 {
				t.Errorf("expected Promoted=0 Held=1, got %+v", res)
			}
		})
		if searchCalls.Load() != 0 || createCalls.Load() != 0 {
			t.Errorf("held PR must not promote while total=7, got search=%d create=%d", searchCalls.Load(), createCalls.Load())
		}
		if !strings.Contains(out, "1 held-limit (0 commented, 1 already-commented)") {
			t.Errorf("unexpected summary:\n%s", out)
		}

		// Once total drops to 5, the held PR promotes.
		delete(allPRs, makePR("repo1", 6, "flooder", 5*time.Hour).URL)
		delete(allPRs, makePR("repo1", 7, "flooder", 6*time.Hour).URL)
		captureOutput(t, func() {
			res := syncMulticaTickets(t.Context(), &MockGHClient{}, mc, nil, 0, nil, allPRs, prItems, nil)
			if res.Promoted != 1 || res.Held != 0 {
				t.Errorf("expected Promoted=1 Held=0 once total=5, got %+v", res)
			}
		})
	})

	t.Run("durable stored PRLimitCommentedAt prevents duplicate comment past GitHub window", func(t *testing.T) {
		t.Setenv(multicaDryRunEnv, "")
		allPRs := map[string]PullRequestDetail{}
		var prItems []ProjectItem
		storedStates := map[string]StoredPRState{}
		for i := range 6 {
			pr := makePR("repo1", i+1, "alice", time.Duration(i)*time.Hour)
			// HasPRLimitComment is false (marker scrolled past GitHub's 30-comment limit).
			allPRs[pr.URL] = pr
			prItems = append(prItems, ProjectItem{ID: fmt.Sprintf("i-%d", i+1), URL: pr.URL})
			if i == 5 {
				storedStates[pr.URL] = StoredPRState{PRURL: pr.URL, PRLimitCommentedAt: base}
			}
		}

		var commentCalls atomic.Int64
		gh := &MockGHClient{
			AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
				commentCalls.Add(1)
				return nil
			},
		}
		res := syncMulticaTickets(t.Context(), gh, &MockMulticaClient{}, nil, 0, storedStates, allPRs, prItems, nil)
		if commentCalls.Load() != 0 || res.Held != 1 {
			t.Errorf("expected 0 comments and Held=1 from durable store, got comments=%d res=%+v", commentCalls.Load(), res)
		}
	})
}

func TestRunWithStore_EndToEndAndCaching(t *testing.T) {
	t.Setenv(multicaDryRunEnv, "")
	t.Setenv(multicaReReviewDryRunEnv, "")

	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	base := signalBase
	oldSHA := "aaaaaaa111111111111111111111111111111111"
	newSHA1 := "bbbbbbb111111111111111111111111111111111"
	newSHA2 := "ccccccc222222222222222222222222222222222"

	makeAlicePR := func(n int) PullRequestDetail {
		u := fmt.Sprintf("https://github.com/kubescape/repo1/pull/%d", n)
		return PullRequestDetail{ID: fmt.Sprintf("id-%d", n), URL: u, Repository: "kubescape/repo1", Author: "alice", CreatedAt: base.Add(time.Duration(n) * time.Hour)}
	}
	reRevURL := "https://github.com/kubescape/repo1/pull/100"

	var currentPRs []PullRequestDetail
	var boardItems []ProjectItem
	var searchCalls, getCalls, addCommentCalls, createCalls, ghCommentCalls atomic.Int64
	var mu sync.Mutex
	commentsByIssue := map[string][]multicaComment{}
	knownTickets := map[string]multicaIssue{
		"repo1 100": {ID: "iss-100", Identifier: "KUB-100", Title: "repo1 100", Status: "in_review", Metadata: map[string]any{}},
	}

	gh := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, currentPRs, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			if board == prTrackingBoard {
				return boardItems, nil
			}
			return nil, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) {
			return "project-" + board, nil
		},
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) {
			return url, nil
		},
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			return "item-" + contentID, nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			return nil
		},
		AddCommentToPRFunc: func(ctx context.Context, prID, body string) error {
			ghCommentCalls.Add(1)
			return nil
		},
	}

	mc := &MockMulticaClient{
		SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
			searchCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			if iss, ok := knownTickets[query]; ok {
				return []multicaIssue{iss}, nil
			}
			return nil, nil
		},
		GetIssueFunc: func(ctx context.Context, issueID string) (multicaIssue, error) {
			getCalls.Add(1)
			mu.Lock()
			defer mu.Unlock()
			for _, iss := range knownTickets {
				if iss.ID == issueID {
					return iss, nil
				}
			}
			return multicaIssue{}, nil
		},
		ListCommentsFunc: func(ctx context.Context, issueID string) ([]multicaComment, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(commentsByIssue[issueID]), nil
		},
		AddCommentFunc: func(ctx context.Context, issueID, content, key string) error {
			addCommentCalls.Add(1)
			return nil
		},
		CreateIssueFunc: func(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
			createCalls.Add(1)
			title := repoName + " " + prNumber
			iss := multicaIssue{
				ID:         "iss-" + prNumber,
				Identifier: "KUB-" + prNumber,
				Title:      title,
				Status:     "in_review",
				Metadata:   map[string]any{},
			}
			mu.Lock()
			knownTickets[title] = iss
			mu.Unlock()
			return iss, nil
		},
	}

	// Run 1: 6 untracked PRs from alice (5 ticketed, 1 held & commented) + re-review PR 100.
	for i := 1; i <= 6; i++ {
		currentPRs = append(currentPRs, makeAlicePR(i))
	}
	currentPRs = append(currentPRs, PullRequestDetail{
		ID: "id-100", URL: reRevURL, Repository: "kubescape/repo1", Author: "bob", CreatedAt: base,
		HeadRefOid:   newSHA1,
		Conversation: []CommentEvent{{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA}},
	})
	boardItems = []ProjectItem{{ID: "item-100", URL: reRevURL}}

	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if createCalls.Load() != 5 || ghCommentCalls.Load() != 1 || addCommentCalls.Load() != 1 {
		t.Fatalf("run 1 counts: create=%d ghComment=%d rereview=%d, want 5/1/1", createCalls.Load(), ghCommentCalls.Load(), addCommentCalls.Load())
	}

	// Run 2: all 6 alice PRs now tracked; PR 100 gets an agent completion comment -> confirms completion once (get=1).
	for i := 1; i <= 6; i++ {
		boardItems = append(boardItems, ProjectItem{ID: fmt.Sprintf("item-%d", i), URL: makeAlicePR(i).URL})
	}
	commentsByIssue["iss-100"] = []multicaComment{
		{AuthorType: "agent", Content: "Rechecked at " + newSHA1, CreatedAt: time.Now().UTC()},
	}
	searchCalls.Store(0)
	getCalls.Store(0)
	addCommentCalls.Store(0)
	createCalls.Store(0)
	ghCommentCalls.Store(0)

	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if searchCalls.Load() != 0 || getCalls.Load() != 1 || addCommentCalls.Load() != 0 || createCalls.Load() != 0 || ghCommentCalls.Load() != 0 {
		t.Fatalf("run 2 expected completion check only (get=1), got search=%d get=%d rereview=%d create=%d ghComment=%d",
			searchCalls.Load(), getCalls.Load(), addCommentCalls.Load(), createCalls.Load(), ghCommentCalls.Load())
	}

	// Run 2b: now that completion is cached, zero Multica calls are made.
	searchCalls.Store(0)
	getCalls.Store(0)
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if searchCalls.Load() != 0 || getCalls.Load() != 0 || addCommentCalls.Load() != 0 || createCalls.Load() != 0 || ghCommentCalls.Load() != 0 {
		t.Fatalf("run 2b expected zero calls from cache, got search=%d get=%d rereview=%d create=%d ghComment=%d",
			searchCalls.Load(), getCalls.Load(), addCommentCalls.Load(), createCalls.Load(), ghCommentCalls.Load())
	}

	// Run 3: alice closes PR 1 (total drops to 5 -> PR 6 promotes), PR 100 gets new commit (skips SearchIssues!),
	// AND newly created PR 2 (whose ticket ID was cached at create time in Run 1) gets a review+new commit -> skips SearchIssues!
	alicePR2 := makeAlicePR(2)
	alicePR2.HeadRefOid = newSHA2
	alicePR2.Conversation = []CommentEvent{{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA}}
	currentPRs = []PullRequestDetail{
		alicePR2, makeAlicePR(3), makeAlicePR(4), makeAlicePR(5), makeAlicePR(6),
		{
			ID: "id-100", URL: reRevURL, Repository: "kubescape/repo1", Author: "bob", CreatedAt: base,
			HeadRefOid:   newSHA2,
			Conversation: []CommentEvent{{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA}},
		},
	}
	searchCalls.Store(0)
	getCalls.Store(0)
	addCommentCalls.Store(0)
	createCalls.Store(0)

	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if createCalls.Load() != 1 || addCommentCalls.Load() != 2 {
		t.Fatalf("run 3 expected promote=1 rereview=2, got create=%d rereview=%d", createCalls.Load(), addCommentCalls.Load())
	}
	// Only promotion searches once (for repo1 6); both re-reviews (PR 100 and PR 2) skip SearchIssues and use GetIssue(cachedID).
	if searchCalls.Load() != 1 || getCalls.Load() != 2 {
		t.Fatalf("run 3 expected search=1 (promotion only) and get=2 (cached re-reviews), got search=%d get=%d", searchCalls.Load(), getCalls.Load())
	}

	rep, err := store.QueryStats(t.Context(), time.Now().UTC().Add(-24*time.Hour))
	if err != nil {
		t.Fatalf("QueryStats() error = %v", err)
	}
	if rep.RunCount != 4 || rep.TicketsCreated != 5 || rep.TicketsPromoted != 1 || rep.LimitComments != 1 || rep.ReReviewsSent != 3 || rep.PromotedAfterLimit != 1 {
		t.Errorf("unexpected end-to-end stats: %+v", rep)
	}
}

func TestRunWithStore_NewRoutingAndReReviewRules(t *testing.T) {
	t.Setenv(multicaDryRunEnv, "")
	t.Setenv(multicaReReviewDryRunEnv, "")

	store, err := OpenStore(":memory:")
	if err != nil {
		t.Fatalf("OpenStore() error = %v", err)
	}
	defer func() { _ = store.Close() }()

	base := signalBase
	oldSHA := "aaaaaaa111111111111111111111111111111111"
	headSHA := "bbbbbbb222222222222222222222222222222222"

	// PR 1: silent re-review + pending CI -> green CI follow-up.
	silentURL := prURL(1)
	// PR 2: comment-only team activity followed by author reply.
	commentOnlyURL := prURL(2)
	// PR 3: needs-rebase + UNKNOWN mergeable.
	conflictLabelURL := prURL(3)
	// PR 4: APPROVED at current head with later author comment.
	approvedURL := prURL(4)
	// PRs 10..15: alice has 6 open PRs; PR 15 is held with pr-limit comment and author replied.
	alicePRs := make([]PullRequestDetail, 0, 6)
	for i := range 6 {
		p := PullRequestDetail{
			ID:        fmt.Sprintf("id-%d", 10+i),
			URL:       prURL(10 + i),
			Author:    "alice",
			CreatedAt: base.Add(time.Duration(i) * time.Hour),
		}
		if i == 5 {
			p.HasPRLimitComment = true
			p.HeadRefOid = headSHA
			p.Conversation = []CommentEvent{
				botAt(base, "matthyx"), // pr-limit marker sets IsBot=true
				at(base.Add(time.Hour), "alice"),
			}
		}
		alicePRs = append(alicePRs, p)
	}

	var mu sync.Mutex
	var updates []fieldUpdate
	var sent []string
	activeRuns := map[string]bool{}
	commentsByIssue := map[string][]multicaComment{}
	issues := map[string]multicaIssue{
		"repo1 1": {ID: "iss-1", Identifier: "KUB-1", Title: "repo1 1", Status: "in_review", Metadata: map[string]any{}},
		"repo1 2": {ID: "iss-2", Identifier: "KUB-2", Title: "repo1 2", Status: "blocked", Metadata: map[string]any{}},
		"repo1 3": {ID: "iss-3", Identifier: "KUB-3", Title: "repo1 3", Status: "in_review", Metadata: map[string]any{}},
	}

	var currentPRs []PullRequestDetail
	boardItems := []ProjectItem{
		{ID: "item-1", URL: silentURL, StatusName: statusNeedsReviewer},
		{ID: "item-2", URL: commentOnlyURL, StatusName: statusNeedsReviewer},
		{ID: "item-3", URL: conflictLabelURL, StatusName: statusNeedsReviewer},
		{ID: "item-4", URL: approvedURL, StatusName: statusNeedsReviewer},
	}
	for i := range 6 {
		st := statusWaitingOnAuthor
		if i == 5 {
			st = statusNeedsReviewer
		}
		boardItems = append(boardItems, ProjectItem{ID: fmt.Sprintf("item-%d", 10+i), URL: prURL(10 + i), StatusName: st})
	}

	gh := &MockGHClient{
		GetRepositoriesFunc: func(ctx context.Context, owner string, limit int) ([]string, error) {
			return []string{"kubescape/repo1"}, nil
		},
		GetIssuesAndPullsFunc: func(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
			return nil, currentPRs, nil
		},
		GetProjectItemsWithStateFunc: func(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
			if board == prTrackingBoard {
				return boardItems, nil
			}
			return nil, nil
		},
		GetProjectIDFunc: func(ctx context.Context, owner, board string) (string, error) { return "project-" + board, nil },
		GetContentIDFunc: func(ctx context.Context, url string) (string, error) { return url, nil },
		AddProjectItemWithIDsFunc: func(ctx context.Context, projectID, contentID string) (string, error) {
			return "item-" + contentID, nil
		},
		GetToArchiveFieldOptionFunc: func(ctx context.Context, owner, board string) (string, string, error) {
			return "field-123", "option-archive", nil
		},
		GetSingleSelectOptionsFunc: func(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
			return statusOptions(), nil
		},
		UpdateProjectItemFieldFunc: func(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
			mu.Lock()
			defer mu.Unlock()
			updates = append(updates, fieldUpdate{projectID, itemID, fieldID, optionID})
			return nil
		},
	}

	mc := &MockMulticaClient{
		SearchIssuesFunc: func(ctx context.Context, query string) ([]multicaIssue, error) {
			if iss, ok := issues[query]; ok {
				iss.Metadata = map[string]any{}
				return []multicaIssue{iss}, nil
			}
			return nil, nil
		},
		GetIssueFunc: func(ctx context.Context, issueID string) (multicaIssue, error) {
			for _, iss := range issues {
				if iss.ID == issueID {
					return iss, nil
				}
			}
			return multicaIssue{}, nil
		},
		HasActiveRunsFunc: func(ctx context.Context, issueID string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			return activeRuns[issueID], nil
		},
		ListCommentsFunc: func(ctx context.Context, issueID string) ([]multicaComment, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(commentsByIssue[issueID]), nil
		},
		AddCommentFunc: func(ctx context.Context, issueID, content, key string) error {
			mu.Lock()
			defer mu.Unlock()
			sent = append(sent, issueID+":"+key)
			return nil
		},
	}

	buildPRs := func(ciState string) []PullRequestDetail {
		prs := []PullRequestDetail{
			{
				ID: "id-1", URL: silentURL, Author: "bob", HeadRefOid: headSHA,
				ReviewDecision: reviewChangesRequested, CIState: ciState,
				Conversation: []CommentEvent{
					{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA},
					at(base.Add(time.Hour), "bob"),
				},
			},
			{
				ID: "id-2", URL: commentOnlyURL, Author: "carol", HeadRefOid: headSHA,
				Conversation: []CommentEvent{at(base, "matthyx"), at(base.Add(time.Hour), "carol")},
			},
			{
				ID: "id-3", URL: conflictLabelURL, Author: "dave", HeadRefOid: headSHA,
				Mergeable: "UNKNOWN", Labels: []Label{{Name: labelNeedsRebase}},
				Conversation: []CommentEvent{
					{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA},
					at(base.Add(time.Hour), "dave"),
				},
			},
			{
				ID: "id-4", URL: approvedURL, Author: "eve", HeadRefOid: headSHA,
				ReviewDecision: reviewApproved,
				Conversation: []CommentEvent{
					{Login: "matthyx", At: base, State: reviewApproved, CommitOID: headSHA},
					at(base.Add(time.Hour), "eve"),
				},
			},
		}
		return append(prs, alicePRs...)
	}

	hasMove := func(itemID, optionID string) bool {
		return slices.Contains(updates, fieldUpdate{"project-" + prTrackingBoard, itemID, "field-123", optionID})
	}

	// Run 1: CI is PENDING for PR 1.
	// Expect: PR 1 & PR 2 receive "check again" (PR 3 skipped for needs-rebase, PR 15 skipped for pr-limit).
	// Expect: PR 3 (merge-conflict), PR 4 (approved), PR 15 (pr-limit-held) move to Waiting on Author; PR 1 stays in Needs Reviewer.
	currentPRs = buildPRs("PENDING")
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if len(sent) != 2 || !slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, "iss-1:") }) ||
		!slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, "iss-2:") }) {
		t.Fatalf("run 1 sent = %v, want iss-1 and iss-2 only", sent)
	}
	if !hasMove("item-3", "option-waiting") || !hasMove("item-4", "option-waiting") || !hasMove("item-15", "option-waiting") {
		t.Fatalf("run 1 expected moves for item-3, item-4, item-15, got %+v", updates)
	}
	if hasMove("item-1", "option-waiting") {
		t.Fatalf("run 1 must not move item-1 before re-review completes: %+v", updates)
	}

	// Run 2: PR 1 still has an active run -> must stay in Needs Reviewer.
	activeRuns["iss-1"] = true
	updates = nil
	sent = nil
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if len(sent) != 0 || hasMove("item-1", "option-waiting") {
		t.Fatalf("run 2 with active run must neither ping nor move item-1, sent=%v updates=%v", sent, updates)
	}

	// Run 3: PR 1 run finishes (still PENDING) with agent comment mentioning headSHA -> confirms completion,
	// still suppressed from moving to Waiting on Author because CI is PENDING.
	activeRuns["iss-1"] = false
	commentsByIssue["iss-1"] = []multicaComment{
		{AuthorType: "agent", Content: "Checked " + headSHA + ", waiting on CI", CreatedAt: time.Now().UTC()},
	}
	updates = nil
	sent = nil
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if len(sent) != 0 || hasMove("item-1", "option-waiting") {
		t.Fatalf("run 3 while CI is PENDING must not re-ping or move item-1, sent=%v updates=%v", sent, updates)
	}

	// Run 4: CI turns SUCCESS for PR 1 -> upgrades to :ci-green and sends a second "check again".
	currentPRs = buildPRs("SUCCESS")
	updates = nil
	sent = nil
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if len(sent) != 1 || !strings.HasSuffix(sent[0], ":ci-green") {
		t.Fatalf("run 4 expected single :ci-green re-review on iss-1, got %v", sent)
	}
	if hasMove("item-1", "option-waiting") {
		t.Fatalf("run 4 must not move item-1 before :ci-green completes: %+v", updates)
	}

	// Run 5: agent finishes :ci-green check silently (CHANGES_REQUESTED remains) -> moves PR 1 to Waiting on Author.
	// Wait briefly past MulticaSyncedAt stored at RFC3339 second precision by setting CreatedAt in the future.
	commentsByIssue["iss-1"] = append(commentsByIssue["iss-1"], multicaComment{
		AuthorType: "agent", Content: "Rechecked after CI green; blocker remains", CreatedAt: time.Now().UTC().Add(time.Minute),
	})
	updates = nil
	sent = nil
	captureOutput(t, func() { RunWithStore(t.Context(), gh, mc, store) })
	if len(sent) != 0 {
		t.Fatalf("run 5 expected no re-reviews, got %v", sent)
	}
	if !hasMove("item-1", "option-waiting") {
		t.Fatalf("run 5 expected item-1 moved to Waiting on Author after :ci-green completed, got %+v", updates)
	}
}
