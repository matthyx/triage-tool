package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shurcooL/githubv4"
)

func TestClassifyReviewStatus(t *testing.T) {
	human := func(login string) CommentEvent { return CommentEvent{Login: login} }
	bot := func(login string) CommentEvent { return CommentEvent{Login: login, IsBot: true} }

	multiTeam := []string{"matthyx", "alice"}

	tests := []struct {
		name   string
		events []CommentEvent
		team   []string
		want   string
	}{
		{
			name:   "empty conversation",
			events: nil,
			want:   "",
		},
		{
			name:   "only bots detected by IsBot",
			events: []CommentEvent{bot("some-ci"), bot("another-ci")},
			want:   "",
		},
		{
			// Proves the deny-list works independently of __typename.
			name:   "only bots detected by login deny-list",
			events: []CommentEvent{human("dependabot"), human("github-actions")},
			want:   "",
		},
		{
			// coderabbitai is the dominant bot on these repos. It is normally caught
			// by __typename; this pins the deny-list as an independent second line.
			name:   "coderabbitai after matthyx, caught by deny-list alone",
			events: []CommentEvent{human("matthyx"), human("coderabbitai")},
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "matthyx spoke last",
			events: []CommentEvent{human("author"), human("matthyx")},
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "matthyx earlier and a human replied",
			events: []CommentEvent{human("matthyx"), human("author")},
			want:   statusNeedsReviewer,
		},
		{
			name:   "matthyx earlier and only a bot spoke after",
			events: []CommentEvent{human("matthyx"), bot("coderabbitai")},
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "matthyx never participated",
			events: []CommentEvent{human("author"), human("reviewer")},
			want:   "",
		},
		{
			name:   "matthyx is the only participant",
			events: []CommentEvent{human("matthyx")},
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "multi-member team: alice spoke last",
			events: []CommentEvent{human("author"), human("alice")},
			team:   multiTeam,
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "multi-member team: matthyx spoke first, alice spoke last",
			events: []CommentEvent{human("matthyx"), human("author"), human("alice")},
			team:   multiTeam,
			want:   statusWaitingOnAuthor,
		},
		{
			name:   "multi-member team: alice spoke earlier and author replied",
			events: []CommentEvent{human("alice"), human("author")},
			team:   multiTeam,
			want:   statusNeedsReviewer,
		},
		{
			name:   "multi-member team: neither matthyx nor alice participated",
			events: []CommentEvent{human("author"), human("reviewer")},
			team:   multiTeam,
			want:   "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			team := tc.team
			if team == nil {
				team = myTeam
			}
			if got := classifyReviewStatus(tc.events, team); got != tc.want {
				t.Errorf("classifyReviewStatus() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResolveStatusName(t *testing.T) {
	tests := []struct {
		name   string
		values []singleSelectValue
		want   string
		// invariantHolds records whether the naive field-name-agnostic
		// "any option named To Archive" rule agrees with resolveStatusName.
		invariantHolds bool
	}{
		{
			name:           "a Status-named field wins",
			values:         []singleSelectValue{{FieldName: statusFieldName, OptionName: statusNeedsReviewer}},
			want:           statusNeedsReviewer,
			invariantHolds: true,
		},
		{
			name:           "differently-named field carrying a managed option name",
			values:         []singleSelectValue{{FieldName: "Workflow State", OptionName: statusToArchive}},
			want:           statusToArchive,
			invariantHolds: true,
		},
		{
			name:           "a Priority-only value resolves to nothing",
			values:         []singleSelectValue{{FieldName: "Priority", OptionName: "High"}},
			want:           "",
			invariantHolds: true,
		},
		{
			name:           "empty input",
			values:         nil,
			want:           "",
			invariantHolds: true,
		},
		{
			// The Status field says one thing while another field carries an option
			// literally named "To Archive". resolveStatusName correctly prefers the
			// Status field, so it disagrees with the naive rule that InArchive still
			// uses. Under fork B4 main.go's InArchive computation is never diffed, so
			// the two representations cannot be reconciled inside this change; this
			// case documents exactly where they part company.
			name: "Status field wins over another field carrying a managed option name",
			values: []singleSelectValue{
				{FieldName: statusFieldName, OptionName: statusNeedsReviewer},
				{FieldName: "Workflow State", OptionName: statusToArchive},
			},
			want:           statusNeedsReviewer,
			invariantHolds: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveStatusName(tc.values)
			if got != tc.want {
				t.Errorf("resolveStatusName() = %q, want %q", got, tc.want)
			}
			anyToArchive := slices.ContainsFunc(tc.values, func(v singleSelectValue) bool {
				return v.OptionName == statusToArchive
			})
			if holds := anyToArchive == (got == statusToArchive); holds != tc.invariantHolds {
				t.Errorf("InArchive/StatusName agreement = %v, want %v", holds, tc.invariantHolds)
			}
		})
	}
}

func TestIsTransientError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "nil error", err: nil, want: false},
		{name: "Something went wrong", err: errors.New("Something went wrong while executing your query on 2026-10-20T10:12:44Z"), want: true},
		{name: "temporary conflict", err: errors.New("temporary conflict occurred"), want: true},
		{name: "secondary rate limit", err: errors.New("You have exceeded a secondary rate limit"), want: true},
		{name: "502 Bad Gateway", err: errors.New("non-200 OK status code: 502 Bad Gateway body: \"\""), want: true},
		{name: "503 Service Unavailable", err: errors.New("non-200 OK status code: 503 Service Unavailable body: \"\""), want: true},
		{name: "504 Gateway Timeout", err: errors.New("non-200 OK status code: 504 Gateway Timeout body: \"\""), want: true},
		{name: "permanent error", err: errors.New("Could not resolve to a Repository with the name 'foo'"), want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTransientError(tc.err); got != tc.want {
				t.Errorf("isTransientError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestWithRetry(t *testing.T) {
	origRetrySleep := retrySleep
	defer func() { retrySleep = origRetrySleep }()

	t.Run("succeeds first attempt without sleep", func(t *testing.T) {
		sleepCalls := 0
		retrySleep = func(d time.Duration) { sleepCalls++ }

		attempts := 0
		err := withRetry(func() error {
			attempts++
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
		if sleepCalls != 0 {
			t.Errorf("sleepCalls = %d, want 0", sleepCalls)
		}
	})

	t.Run("retries transient error with jittered backoff", func(t *testing.T) {
		var sleptDurations []time.Duration
		retrySleep = func(d time.Duration) {
			sleptDurations = append(sleptDurations, d)
		}

		attempts := 0
		transientErr := errors.New("Something went wrong")
		err := withRetry(func() error {
			attempts++
			if attempts < 3 {
				return transientErr
			}
			return nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if attempts != 3 {
			t.Errorf("attempts = %d, want 3", attempts)
		}
		if len(sleptDurations) != 2 {
			t.Fatalf("len(sleptDurations) = %d, want 2", len(sleptDurations))
		}
		// First backoff is 500ms, sleep should be in [250ms, 500ms]
		if sleptDurations[0] < 250*time.Millisecond || sleptDurations[0] > 500*time.Millisecond {
			t.Errorf("sleptDurations[0] = %v, want [250ms, 500ms]", sleptDurations[0])
		}
		// Second backoff is 1000ms, sleep should be in [500ms, 1000ms]
		if sleptDurations[1] < 500*time.Millisecond || sleptDurations[1] > 1000*time.Millisecond {
			t.Errorf("sleptDurations[1] = %v, want [500ms, 1000ms]", sleptDurations[1])
		}
	})

	t.Run("does not retry permanent error", func(t *testing.T) {
		sleepCalls := 0
		retrySleep = func(d time.Duration) { sleepCalls++ }

		attempts := 0
		permanentErr := errors.New("fatal query error")
		err := withRetry(func() error {
			attempts++
			return permanentErr
		})
		if !errors.Is(err, permanentErr) {
			t.Fatalf("err = %v, want permanentErr", err)
		}
		if attempts != 1 {
			t.Errorf("attempts = %d, want 1", attempts)
		}
		if sleepCalls != 0 {
			t.Errorf("sleepCalls = %d, want 0", sleepCalls)
		}
	})

	t.Run("exhausts retries on persistent transient error", func(t *testing.T) {
		sleepCalls := 0
		retrySleep = func(d time.Duration) { sleepCalls++ }

		attempts := 0
		transientErr := errors.New("Something went wrong")
		err := withRetry(func() error {
			attempts++
			return transientErr
		})
		if !errors.Is(err, transientErr) {
			t.Fatalf("err = %v, want transientErr", err)
		}
		if attempts != 5 {
			t.Errorf("attempts = %d, want 5", attempts)
		}
		if sleepCalls != 4 {
			t.Errorf("sleepCalls = %d, want 4", sleepCalls)
		}
	})
}

func TestRealGHClient_GetToArchiveItems(t *testing.T) {
	var requests []map[string]any
	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		requests = append(requests, req.Variables)

		w.Header().Set("Content-Type", "application/json")
		if req.Variables["cursor"] == nil {
			_, _ = w.Write([]byte(`{
				"data": {
					"organization": {
						"projectV2": {
							"items": {
								"nodes": [
									{
										"id": "item-1",
										"isArchived": false,
										"content": {"url": "https://github.com/kubescape/repo1/issues/1", "state": "CLOSED"}
									},
									{
										"id": "item-archived",
										"isArchived": true,
										"content": {"url": "https://github.com/kubescape/repo1/issues/2", "state": "CLOSED"}
									},
									{
										"id": "item-draft",
										"isArchived": false,
										"content": {}
									}
								],
								"pageInfo": {"hasNextPage": true, "endCursor": "cursor-1"}
							}
						}
					}
				}
			}`))
			return
		}

		_, _ = w.Write([]byte(`{
			"data": {
				"organization": {
					"projectV2": {
						"items": {
							"nodes": [
								{
									"id": "item-1",
									"isArchived": false,
									"content": {"url": "https://github.com/kubescape/repo1/issues/1", "state": "CLOSED"}
								},
								{
									"id": "item-2",
									"isArchived": false,
									"content": {"url": "https://github.com/kubescape/repo1/issues/3", "state": "OPEN"}
								},
								{
									"id": "item-3",
									"isArchived": false,
									"content": {"url": "https://github.com/kubescape/repo1/pull/4", "state": "MERGED"}
								}
							],
							"pageInfo": {"hasNextPage": false, "endCursor": ""}
						}
					}
				}
			}
		}`))
	}))

	client := &RealGHClient{
		v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
	}

	items, err := client.GetToArchiveItems(t.Context(), "kubescape", prTrackingBoard, 100)
	if err != nil {
		t.Fatalf("GetToArchiveItems() error = %v", err)
	}

	if len(requests) != 2 {
		t.Fatalf("expected 2 paginated requests, got %d", len(requests))
	}
	if got := requests[0]["filterQuery"]; got != `status:"To Archive"` {
		t.Errorf("page 1 filterQuery = %v, want %q", got, `status:"To Archive"`)
	}
	if got := requests[1]["cursor"]; got != "cursor-1" {
		t.Errorf("page 2 cursor = %v, want %q", got, "cursor-1")
	}

	want := []ProjectItem{
		{ID: "item-1", URL: "https://github.com/kubescape/repo1/issues/1", Closed: true, InArchive: true, StatusName: statusToArchive},
		{ID: "item-2", URL: "https://github.com/kubescape/repo1/issues/3", Closed: false, InArchive: true, StatusName: statusToArchive},
		{ID: "item-3", URL: "https://github.com/kubescape/repo1/pull/4", Closed: true, InArchive: true, StatusName: statusToArchive},
	}
	if !slices.Equal(items, want) {
		t.Errorf("GetToArchiveItems() = %+v, want %+v", items, want)
	}
}

func TestRealGHClient_ArchiveProjectItem(t *testing.T) {
	origRetrySleep := retrySleep
	defer func() { retrySleep = origRetrySleep }()
	retrySleep = func(time.Duration) {}

	var attempts atomic.Int64
	var gotQuery string
	var gotInput map[string]any

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		gotQuery = req.Query
		if input, ok := req.Variables["input"].(map[string]any); ok {
			gotInput = input
		}

		w.Header().Set("Content-Type", "application/json")
		if attempts.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"errors": [{"message": "Something went wrong"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"data": {"archiveProjectV2Item": {"clientMutationId": "mut-1"}}}`))
	}))

	client := &RealGHClient{
		v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
	}

	if err := client.ArchiveProjectItem(t.Context(), "project-4", "item-99"); err != nil {
		t.Fatalf("ArchiveProjectItem() error = %v", err)
	}

	if attempts.Load() != 2 {
		t.Errorf("expected 2 attempts (1 transient retry), got %d", attempts.Load())
	}
	if !slices.Contains([]string{gotInput["projectId"].(string)}, "project-4") || gotInput["itemId"] != "item-99" {
		t.Errorf("unexpected mutation input: %+v", gotInput)
	}
	if gotQuery == "" {
		t.Fatal("expected non-empty mutation query")
	}
}

func TestRealGHClient_GetIssuesAndPulls(t *testing.T) {
	origRetrySleep := retrySleep
	defer func() { retrySleep = origRetrySleep }()
	retrySleep = func(time.Duration) {}

	t.Run("invalid repo format fails before making requests", func(t *testing.T) {
		var calls atomic.Int64
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
		}))
		client := &RealGHClient{
			v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
		}
		if _, _, err := client.GetIssuesAndPulls(t.Context(), "kubescape", 100); err == nil {
			t.Fatal("expected error for invalid repo format, got nil")
		}
		if calls.Load() != 0 {
			t.Errorf("expected 0 HTTP calls, got %d", calls.Load())
		}
	})

	t.Run("paginates issues and pulls separately with capped PR page size and retry", func(t *testing.T) {
		var issueRequests []map[string]any
		var prRequests []map[string]any
		var prAttempts atomic.Int64

		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Query     string         `json:"query"`
				Variables map[string]any `json:"variables"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Fatalf("decode request: %v", err)
			}

			switch {
			case strings.Contains(req.Query, "issues("):
				issueRequests = append(issueRequests, req.Variables)
				w.Header().Set("Content-Type", "application/json")
				if req.Variables["cursor"] == nil {
					_, _ = w.Write([]byte(`{
						"data": {
							"repository": {
								"issues": {
									"nodes": [
										{"url": "https://github.com/kubescape/kubescape/issues/1"},
										{"url": "https://github.com/kubescape/kubescape/issues/2"}
									],
									"pageInfo": {"hasNextPage": true, "endCursor": "issue-cursor-1"}
								}
							}
						}
					}`))
					return
				}
				_, _ = w.Write([]byte(`{
					"data": {
						"repository": {
							"issues": {
								"nodes": [
									{"url": "https://github.com/kubescape/kubescape/issues/2"},
									{"url": "https://github.com/kubescape/kubescape/issues/3"}
								],
								"pageInfo": {"hasNextPage": false, "endCursor": ""}
							}
						}
					}
				}`))

			case strings.Contains(req.Query, "pullRequests("):
				prRequests = append(prRequests, req.Variables)
				if prAttempts.Add(1) == 1 {
					http.Error(w, "Bad Gateway", http.StatusBadGateway)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				if req.Variables["cursor"] == nil {
					_, _ = w.Write([]byte(`{
						"data": {
							"repository": {
								"pullRequests": {
									"nodes": [
										{
											"id": "pr-id-1",
											"url": "https://github.com/kubescape/kubescape/pull/101",
											"title": "First PR",
											"isDraft": false,
											"createdAt": "2026-12-10T08:00:00Z",
											"updatedAt": "2026-12-14T10:00:00Z",
											"reviewDecision": "REVIEW_REQUIRED",
											"mergeable": "MERGEABLE",
											"headRefOid": "headsha1234567890",
											"author": {"login": "alice", "__typename": "User"},
											"labels": {"nodes": [{"id": "lbl-1", "name": "needs-rebase"}]},
											"commits": {"nodes": [{"commit": {"committedDate": "2026-12-14T09:00:00Z", "statusCheckRollup": {"state": "SUCCESS"}}}]},
											"comments": {"nodes": [{"createdAt": "2026-12-14T09:30:00Z", "author": {"login": "alice", "__typename": "User"}, "body": "hello\n` + prLimitCommentMarker + `"}]},
											"reviews": {"nodes": [
												{"submittedAt": null, "state": "PENDING", "author": {"login": "matthyx", "__typename": "User"}, "commit": {"oid": "pendingsha"}},
												{"submittedAt": "2026-12-14T09:15:00Z", "state": "COMMENTED", "author": {"login": "coderabbitai", "__typename": "Bot"}, "commit": {"oid": "botrevsha123"}},
												{"submittedAt": "2026-12-14T09:45:00Z", "state": "CHANGES_REQUESTED", "author": {"login": "matthyx", "__typename": "User"}, "commit": null}
											]},
											"userContentEdits": {"nodes": [
												{"editedAt": "2026-12-14T09:55:00Z", "editor": {"login": "coderabbitai", "__typename": "Bot"}},
												{"editedAt": "2026-12-14T09:50:00Z", "editor": {"login": "alice", "__typename": "User"}},
												{"editedAt": "2026-12-14T09:10:00Z", "editor": {"login": "alice", "__typename": "User"}}
											]}
										}
									],
									"pageInfo": {"hasNextPage": true, "endCursor": "pr-cursor-1"}
								}
							}
						}
					}`))
					return
				}
				_, _ = w.Write([]byte(`{
					"data": {
						"repository": {
							"pullRequests": {
								"nodes": [
									{
										"id": "pr-id-1",
										"url": "https://github.com/kubescape/kubescape/pull/101",
										"title": "First PR",
										"isDraft": false,
										"updatedAt": "2026-12-14T10:00:00Z",
										"reviewDecision": "REVIEW_REQUIRED",
										"mergeable": "MERGEABLE",
										"author": {"login": "alice", "__typename": "User"},
										"labels": {"nodes": []},
										"commits": {"nodes": []},
										"comments": {"nodes": []},
										"reviews": {"nodes": []}
									},
									{
										"id": "pr-id-2",
										"url": "https://github.com/kubescape/kubescape/pull/6764",
										"title": "Second PR",
										"isDraft": false,
										"createdAt": "2026-12-12T11:00:00Z",
										"updatedAt": "2026-12-14T18:54:07Z",
										"reviewDecision": "REVIEW_REQUIRED",
										"mergeable": "MERGEABLE",
										"author": {"login": "dependabot", "__typename": "Bot"},
										"labels": {"nodes": []},
										"commits": {"nodes": []},
										"comments": {"nodes": []},
										"reviews": {"nodes": []}
									}
								],
								"pageInfo": {"hasNextPage": false, "endCursor": ""}
							}
						}
					}
				}`))

			default:
				t.Fatalf("unexpected query: %s", req.Query)
			}
		}))

		client := &RealGHClient{
			v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
		}

		issues, pulls, err := client.GetIssuesAndPulls(t.Context(), "kubescape/kubescape", 100)
		if err != nil {
			t.Fatalf("GetIssuesAndPulls() error = %v", err)
		}

		if len(issueRequests) != 2 {
			t.Fatalf("expected 2 issue page requests, got %d", len(issueRequests))
		}
		if got := issueRequests[0]["limit"]; got != float64(100) {
			t.Errorf("issue page 1 limit = %v, want 100", got)
		}
		if got := issueRequests[1]["cursor"]; got != "issue-cursor-1" {
			t.Errorf("issue page 2 cursor = %v, want %q", got, "issue-cursor-1")
		}

		// 1 initial 502 attempt + 1 retried page 1 + 1 page 2 = 3 PR requests.
		if len(prRequests) != 3 {
			t.Fatalf("expected 3 PR requests (including 1 retry), got %d", len(prRequests))
		}
		if got := prRequests[0]["limit"]; got != float64(prPageLimit) {
			t.Errorf("PR page 1 limit = %v, want %d", got, prPageLimit)
		}
		if got := prRequests[2]["cursor"]; got != "pr-cursor-1" {
			t.Errorf("PR page 2 cursor = %v, want %q", got, "pr-cursor-1")
		}

		wantIssues := []string{
			"https://github.com/kubescape/kubescape/issues/1",
			"https://github.com/kubescape/kubescape/issues/2",
			"https://github.com/kubescape/kubescape/issues/3",
		}
		if !slices.Equal(issues, wantIssues) {
			t.Errorf("issues = %v, want %v", issues, wantIssues)
		}

		if len(pulls) != 2 {
			t.Fatalf("len(pulls) = %d, want 2", len(pulls))
		}
		if pulls[0].URL != "https://github.com/kubescape/kubescape/pull/101" ||
			pulls[1].URL != "https://github.com/kubescape/kubescape/pull/6764" {
			t.Errorf("unexpected pull URLs: %+v", pulls)
		}

		p0 := pulls[0]
		wantCreatedAt := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
		wantCommitAt := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
		wantBodyEditAt := time.Date(2026, 12, 14, 9, 50, 0, 0, time.UTC)
		if p0.Repository != "kubescape/kubescape" ||
			p0.Author != "alice" ||
			p0.AuthorIsBot ||
			!p0.CreatedAt.Equal(wantCreatedAt) ||
			!p0.HasPRLimitComment ||
			p0.CIState != "SUCCESS" ||
			p0.HeadRefOid != "headsha1234567890" ||
			!p0.LastCommitAt.Equal(wantCommitAt) ||
			!p0.LastAuthorBodyEditAt.Equal(wantBodyEditAt) ||
			!slices.Equal(p0.Labels, []Label{{ID: "lbl-1", Name: "needs-rebase"}}) {
			t.Errorf("unexpected PR[0] fields: %+v", p0)
		}
		p1 := pulls[1]
		wantP1CreatedAt := time.Date(2026, 12, 12, 11, 0, 0, 0, time.UTC)
		if !p1.AuthorIsBot || p1.HasPRLimitComment || !p1.CreatedAt.Equal(wantP1CreatedAt) {
			t.Errorf("unexpected PR[1] fields: %+v", p1)
		}
		wantConv := []CommentEvent{
			{Login: "coderabbitai", IsBot: true, At: time.Date(2026, 12, 14, 9, 15, 0, 0, time.UTC), State: "COMMENTED", CommitOID: "botrevsha123"},
			// Contains prLimitCommentMarker, so it is treated as automated even though author is a User.
			{Login: "alice", IsBot: true, At: time.Date(2026, 12, 14, 9, 30, 0, 0, time.UTC)},
			{Login: "matthyx", IsBot: false, At: time.Date(2026, 12, 14, 9, 45, 0, 0, time.UTC), State: "CHANGES_REQUESTED", CommitOID: ""},
		}
		if !slices.Equal(p0.Conversation, wantConv) {
			t.Errorf("PR[0].Conversation = %+v, want %+v", p0.Conversation, wantConv)
		}
	})
}

func TestRealGHClient_GetRepositories(t *testing.T) {
	origRetrySleep := retrySleep
	defer func() { retrySleep = origRetrySleep }()
	retrySleep = func(time.Duration) {}

	var attempts atomic.Int64
	var requests []map[string]any

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		requests = append(requests, req.Variables)

		if attempts.Add(1) == 1 {
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if req.Variables["cursor"] == nil {
			_, _ = w.Write([]byte(`{
				"data": {
					"organization": {
						"repositories": {
							"nodes": [
								{"name": "repo-empty", "issues": {"totalCount": 0}, "pullRequests": {"totalCount": 0}},
								{"name": "repo-issues", "issues": {"totalCount": 3}, "pullRequests": {"totalCount": 0}}
							],
							"pageInfo": {"hasNextPage": true, "endCursor": "repo-cursor-1"}
						}
					}
				}
			}`))
			return
		}

		_, _ = w.Write([]byte(`{
			"data": {
				"organization": {
					"repositories": {
						"nodes": [
							{"name": "repo-issues", "issues": {"totalCount": 3}, "pullRequests": {"totalCount": 0}},
							{"name": "repo-prs", "issues": {"totalCount": 0}, "pullRequests": {"totalCount": 2}}
						],
						"pageInfo": {"hasNextPage": false, "endCursor": ""}
					}
				}
			}
		}`))
	}))

	client := &RealGHClient{
		v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
	}

	got, err := client.GetRepositories(t.Context(), "kubescape", 100)
	if err != nil {
		t.Fatalf("GetRepositories() error = %v", err)
	}

	// 1 initial 502 attempt + 1 retried page 1 + 1 page 2 = 3 requests.
	if len(requests) != 3 {
		t.Fatalf("expected 3 requests (including 1 retry), got %d", len(requests))
	}
	if got := requests[2]["cursor"]; got != "repo-cursor-1" {
		t.Errorf("page 2 cursor = %v, want %q", got, "repo-cursor-1")
	}

	want := []string{"kubescape/repo-issues", "kubescape/repo-prs"}
	if !slices.Equal(got, want) {
		t.Errorf("GetRepositories() = %v, want %v", got, want)
	}
}

func TestRealGHClient_AddCommentToPR(t *testing.T) {
	origRetrySleep := retrySleep
	defer func() { retrySleep = origRetrySleep }()
	retrySleep = func(time.Duration) {}

	var attempts atomic.Int64
	var gotQuery string
	var gotInput map[string]any

	srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode request: %v", err)
		}
		gotQuery = req.Query
		if input, ok := req.Variables["input"].(map[string]any); ok {
			gotInput = input
		}
		if attempts.Add(1) == 1 {
			http.Error(w, "Bad Gateway", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":{"addComment":{"clientMutationId":""}}}`))
	}))

	client := &RealGHClient{
		v4Client: githubv4.NewEnterpriseClient("http://example.com/graphql", srv.Client()),
	}

	body := formatPRLimitComment(7, 5)
	if err := client.AddCommentToPR(t.Context(), "pr-id-42", body); err != nil {
		t.Fatalf("AddCommentToPR() error = %v", err)
	}
	if attempts.Load() != 2 {
		t.Errorf("expected 2 attempts (1 transient retry), got %d", attempts.Load())
	}
	if !strings.Contains(gotQuery, "addComment(") {
		t.Errorf("expected addComment mutation, got %q", gotQuery)
	}
	if gotInput["subjectId"] != "pr-id-42" || gotInput["body"] != body {
		t.Errorf("unexpected mutation input: %+v", gotInput)
	}
}
