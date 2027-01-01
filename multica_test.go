package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestParsePRRepoAndNumber(t *testing.T) {
	tests := []struct {
		url      string
		wantRepo string
		wantNum  string
		wantOK   bool
	}{
		{
			url:      "https://github.com/kubescape/node-agent/pull/808",
			wantRepo: "node-agent",
			wantNum:  "808",
			wantOK:   true,
		},
		{
			url:      "https://github.com/matthyx/triage-tool/pull/42",
			wantRepo: "triage-tool",
			wantNum:  "42",
			wantOK:   true,
		},
		{
			url:      "https://github.com/kubescape/node-agent/issues/808",
			wantRepo: "",
			wantNum:  "",
			wantOK:   false,
		},
		{
			url:      "invalid-url",
			wantRepo: "",
			wantNum:  "",
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		repo, num, ok := parsePRRepoAndNumber(tt.url)
		if repo != tt.wantRepo || num != tt.wantNum || ok != tt.wantOK {
			t.Errorf("parsePRRepoAndNumber(%q) = (%q, %q, %v); want (%q, %q, %v)",
				tt.url, repo, num, ok, tt.wantRepo, tt.wantNum, tt.wantOK)
		}
	}
}

func TestMulticaIssueInvocation(t *testing.T) {
	dir := t.TempDir()
	capture := filepath.Join(dir, "args")
	t.Setenv("MULTICA_TEST_ARGS", capture)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	script := "#!/bin/sh\nprintf '%s\\0' \"$@\" > \"$MULTICA_TEST_ARGS\"\nprintf '{\"id\":\"iss-808\",\"identifier\":\"KUB-808\",\"title\":\"node-agent 808\",\"status\":\"todo\"}'\n"
	if err := os.WriteFile(filepath.Join(dir, "multica"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	url := "https://github.com/kubescape/node-agent/pull/808"
	gotIssue, err := NewRealMulticaClient().CreateIssue(t.Context(), "node-agent", "808", url)
	if err != nil {
		t.Fatal(err)
	}
	if gotIssue.ID != "iss-808" || gotIssue.Identifier != "KUB-808" || gotIssue.Status != "todo" {
		t.Fatalf("unexpected created issue: %+v", gotIssue)
	}
	data, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	wantPrefix := []string{"issue", "create", "--assignee", "Codex", "--title", "node-agent 808", "--description"}
	wantSuffix := []string{"--output", "json"}
	if len(args) != 10 || !slices.Equal(args[:7], wantPrefix) || !slices.Equal(args[8:], wantSuffix) {
		t.Fatalf("unexpected command arguments: %q", args)
	}
	wantDescription, err := renderPRReviewPrompt(url)
	if err != nil {
		t.Fatal(err)
	}
	if args[7] != wantDescription || !strings.Contains(args[7], url) || strings.Contains(args[7], "{{.PRURL}}") {
		t.Fatalf("unexpected description: %q", args[7])
	}
}

func TestParseCreatedMulticaIssue(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want multicaIssue
	}{
		{
			name: "direct issue json",
			out:  `{"id":"iss-1","identifier":"KUB-1","title":"repo 1","status":"todo"}`,
			want: multicaIssue{ID: "iss-1", Identifier: "KUB-1", Title: "repo 1", Status: "todo"},
		},
		{
			name: "wrapped issue json",
			out:  `{"issue":{"id":"iss-2","identifier":"KUB-2","title":"repo 2","status":"in_progress"}}`,
			want: multicaIssue{ID: "iss-2", Identifier: "KUB-2", Title: "repo 2", Status: "in_progress"},
		},
		{
			name: "empty output",
			out:  "   ",
			want: multicaIssue{},
		},
		{
			name: "non-json output ignored safely",
			out:  "Created KUB-3",
			want: multicaIssue{},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseCreatedMulticaIssue([]byte(tc.out))
			if got.ID != tc.want.ID || got.Identifier != tc.want.Identifier || got.Title != tc.want.Title || got.Status != tc.want.Status {
				t.Errorf("parseCreatedMulticaIssue(%q) = %+v, want %+v", tc.out, got, tc.want)
			}
		})
	}
}

func TestNeedsReReview(t *testing.T) {
	base := signalBase
	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"

	rev := func(at time.Time, login, state, sha string) CommentEvent {
		return CommentEvent{Login: login, At: at, State: state, CommitOID: sha}
	}

	tests := []struct {
		name        string
		pr          PullRequestDetail
		wantOK      bool
		wantTrigger reReviewTrigger
	}{
		{
			name: "team review on old SHA and new head SHA triggers",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA},
		},
		{
			name: "team review already on head SHA with no post-review activity does not trigger",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "bot review on new head SHA does not mask old team review",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
					{Login: "coderabbitai", IsBot: true, At: base.Add(time.Hour), State: "COMMENTED", CommitOID: newSHA},
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA},
		},
		{
			name: "author inline reply review on new head SHA triggers combined commit and comment",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "entlein", reviewChangesRequested, oldSHA),
					rev(base.Add(time.Hour), "author", "COMMENTED", newSHA),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:           "new-commit+author-comment",
				Key:              newSHA + "@" + base.Add(time.Hour).UTC().Format(time.RFC3339),
				HasNewCommit:     true,
				LastReviewCommit: oldSHA,
				ActivityAt:       base.Add(time.Hour),
			},
		},
		{
			name: "comment-only team interaction followed by author reply triggers fallback",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					at(base, "matthyx"),
					at(base.Add(time.Hour), "author"),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:     "author-comment",
				Key:        newSHA + "@" + base.Add(time.Hour).UTC().Format(time.RFC3339),
				ActivityAt: base.Add(time.Hour),
			},
		},
		{
			name: "comment-only team interaction followed by newer commit triggers fallback",
			pr: PullRequestDetail{
				Author:       "author",
				HeadRefOid:   newSHA,
				LastCommitAt: base.Add(time.Hour),
				Conversation: []CommentEvent{
					at(base, "matthyx"),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true},
		},
		{
			name: "comment-only team interaction followed by newer commit and author reply triggers combined",
			pr: PullRequestDetail{
				Author:       "author",
				HeadRefOid:   newSHA,
				LastCommitAt: base.Add(30 * time.Minute),
				Conversation: []CommentEvent{
					at(base, "matthyx"),
					at(base.Add(time.Hour), "author"),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:       "new-commit+author-comment",
				Key:          newSHA + "@" + base.Add(time.Hour).UTC().Format(time.RFC3339),
				HasNewCommit: true,
				ActivityAt:   base.Add(time.Hour),
			},
		},
		{
			name: "comment-only team interaction with no subsequent author update does not trigger",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					at(base, "matthyx"),
				},
			},
			wantOK: false,
		},
		{
			name: "pr-limit bot comment followed by author reply does not trigger",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					botAt(base, "matthyx"),
					at(base.Add(time.Hour), "author"),
				},
			},
			wantOK: false,
		},
		{
			name: "UNKNOWN mergeable with needs-rebase label is skipped as conflicting",
			pr: PullRequestDetail{
				Author:     "author",
				Mergeable:  "UNKNOWN",
				Labels:     []Label{{Name: labelNeedsRebase}},
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "MERGEABLE with stale needs-rebase label is not skipped",
			pr: PullRequestDetail{
				Author:     "author",
				Mergeable:  mergeableMergeable,
				Labels:     []Label{{Name: labelNeedsRebase}},
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA},
		},
		{
			name: "draft PR with new commit after team review still triggers",
			pr: PullRequestDetail{
				Author:     "author",
				IsDraft:    true,
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA},
		},
		{
			name: "conflicting PR is skipped",
			pr: PullRequestDetail{
				Author:     "author",
				Mergeable:  mergeableConflicting,
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "manual-review label skips PR",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Labels:     []Label{{Name: labelManualReview}},
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "team-authored PR is skipped",
			pr: PullRequestDetail{
				Author:     "matthyx",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "entlein", "COMMENTED", oldSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "GCd review commit OID with non-empty HeadRefOid triggers",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, ""),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: ""},
		},
		{
			name: "newest team review matches head SHA even if earlier team review was old",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, oldSHA),
					rev(base.Add(time.Hour), "entlein", reviewApproved, newSHA),
				},
			},
			wantOK: false,
		},
		{
			name: "author description edit after CHANGES_REQUESTED on same commit triggers",
			pr: PullRequestDetail{
				Author:               "author",
				HeadRefOid:           newSHA,
				LastAuthorBodyEditAt: base.Add(time.Hour),
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:           "description-edited",
				Key:              newSHA + "@" + base.Add(time.Hour).UTC().Format(time.RFC3339),
				LastReviewCommit: newSHA,
				ActivityAt:       base.Add(time.Hour),
			},
		},
		{
			name: "author comment after CHANGES_REQUESTED on same commit triggers",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					at(base.Add(time.Hour), "author"),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:           "author-comment",
				Key:              newSHA + "@" + base.Add(time.Hour).UTC().Format(time.RFC3339),
				LastReviewCommit: newSHA,
				ActivityAt:       base.Add(time.Hour),
			},
		},
		{
			name: "author inline review reply after CHANGES_REQUESTED on same commit triggers",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					rev(base.Add(2*time.Hour), "author", "COMMENTED", newSHA),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:           "author-comment",
				Key:              newSHA + "@" + base.Add(2*time.Hour).UTC().Format(time.RFC3339),
				LastReviewCommit: newSHA,
				ActivityAt:       base.Add(2 * time.Hour),
			},
		},
		{
			name: "description edit followed by later author comment picks newer author-comment",
			pr: PullRequestDetail{
				Author:               "author",
				HeadRefOid:           newSHA,
				LastAuthorBodyEditAt: base.Add(time.Hour),
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					at(base.Add(time.Hour+3*time.Second), "author"),
				},
			},
			wantOK: true,
			wantTrigger: reReviewTrigger{
				Reason:           "author-comment",
				Key:              newSHA + "@" + base.Add(time.Hour+3*time.Second).UTC().Format(time.RFC3339),
				LastReviewCommit: newSHA,
				ActivityAt:       base.Add(time.Hour + 3*time.Second),
			},
		},
		{
			name: "author comment and edit after APPROVED on same commit do not trigger",
			pr: PullRequestDetail{
				Author:               "author",
				HeadRefOid:           newSHA,
				LastAuthorBodyEditAt: base.Add(time.Hour),
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewApproved, newSHA),
					at(base.Add(2*time.Hour), "author"),
				},
			},
			wantOK: false,
		},
		{
			name: "author comment and edit followed by newer team comment do not trigger",
			pr: PullRequestDetail{
				Author:               "author",
				HeadRefOid:           newSHA,
				LastAuthorBodyEditAt: base.Add(time.Hour),
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					at(base.Add(2*time.Hour), "author"),
					at(base.Add(3*time.Hour), "entlein"),
				},
			},
			wantOK: false,
		},
		{
			name: "bot comment after CHANGES_REQUESTED on same commit does not trigger",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					botAt(base.Add(time.Hour), "coderabbitai"),
				},
			},
			wantOK: false,
		},
		{
			name: "third-party human comment after CHANGES_REQUESTED on same commit does not trigger",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewChangesRequested, newSHA),
					at(base.Add(time.Hour), "thirdparty"),
				},
			},
			wantOK: false,
		},
		{
			name: "new commit plus later author comment after APPROVED does not attach author-comment",
			pr: PullRequestDetail{
				Author:     "author",
				HeadRefOid: newSHA,
				Conversation: []CommentEvent{
					rev(base, "matthyx", reviewApproved, oldSHA),
					at(base.Add(time.Hour), "author"),
				},
			},
			wantOK:      true,
			wantTrigger: reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTrigger, gotOK := needsReReview(tc.pr, myTeam)
			if gotOK != tc.wantOK || gotTrigger.Reason != tc.wantTrigger.Reason ||
				gotTrigger.Key != tc.wantTrigger.Key ||
				gotTrigger.HasNewCommit != tc.wantTrigger.HasNewCommit ||
				gotTrigger.LastReviewCommit != tc.wantTrigger.LastReviewCommit ||
				!gotTrigger.ActivityAt.Equal(tc.wantTrigger.ActivityAt) {
				t.Errorf("needsReReview() = (%+v, %v), want (%+v, %v)", gotTrigger, gotOK, tc.wantTrigger, tc.wantOK)
			}
		})
	}
}

func TestSelectMatchingMulticaIssue(t *testing.T) {
	base := signalBase
	issues := []multicaIssue{
		{ID: "comment-hit", Identifier: "KUB-1", Title: "kubescape 6890", Status: "in_review", UpdatedAt: base.Add(5 * time.Hour)},
		{ID: "cancelled-hit", Identifier: "KUB-2", Title: "kubescape 6889", Status: "cancelled", UpdatedAt: base.Add(4 * time.Hour)},
		{ID: "done-older", Identifier: "KUB-3", Title: "kubescape 6889", Status: "done", UpdatedAt: base.Add(3 * time.Hour)},
		{ID: "active-hit", Identifier: "KUB-4", Title: "kubescape 6889", Status: "in_review", UpdatedAt: base.Add(time.Hour)},
	}

	got, ok := selectMatchingMulticaIssue(issues, "kubescape 6889")
	if !ok || got.ID != "active-hit" {
		t.Fatalf("selectMatchingMulticaIssue() = (%+v, %v), want active-hit", got, ok)
	}

	onlyDone := []multicaIssue{
		{ID: "done-old", Identifier: "KUB-5", Title: "kubescape 6889", Status: "done", UpdatedAt: base},
		{ID: "done-new", Identifier: "KUB-6", Title: "kubescape 6889", Status: "done", UpdatedAt: base.Add(time.Hour)},
	}
	got, ok = selectMatchingMulticaIssue(onlyDone, "kubescape 6889")
	if !ok || got.ID != "done-new" {
		t.Fatalf("selectMatchingMulticaIssue(onlyDone) = (%+v, %v), want done-new", got, ok)
	}

	if _, ok := selectMatchingMulticaIssue(issues, "kubescape 9999"); ok {
		t.Fatal("expected no match for unrelated title")
	}
}

func TestAgentCommentMentionsSHA(t *testing.T) {
	headSHA := "10f27c00abcd1234567890abcdef1234567890ef"
	tests := []struct {
		name     string
		comments []multicaComment
		want     bool
	}{
		{
			name:     "full 40-char SHA in agent comment",
			comments: []multicaComment{{AuthorType: "agent", Content: "Rechecked PR at " + headSHA + " against master."}},
			want:     true,
		},
		{
			name:     "backticked 8-char prefix in agent comment",
			comments: []multicaComment{{AuthorType: "agent", Content: "Rechecked [PR #6786](...) at `10f27c00`."}},
			want:     true,
		},
		{
			name:     "exact 7-char prefix in agent comment",
			comments: []multicaComment{{AuthorType: "agent", Content: "head 10F27C0 looks good"}},
			want:     true,
		},
		{
			name:     "member comment mentioning SHA is ignored",
			comments: []multicaComment{{AuthorType: "member", Content: "please check " + headSHA}},
			want:     false,
		},
		{
			name:     "different SHA sharing 8-char prefix does not match",
			comments: []multicaComment{{AuthorType: "agent", Content: "Reviewed `10f27c00deadbeef` earlier"}},
			want:     false,
		},
		{
			name:     "hex char immediately before prefix does not match",
			comments: []multicaComment{{AuthorType: "agent", Content: "Commit a10f27c00abcd is unrelated"}},
			want:     false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentCommentMentionsSHA(tc.comments, headSHA); got != tc.want {
				t.Errorf("agentCommentMentionsSHA() = %v, want %v", got, tc.want)
			}
		})
	}
	if agentCommentMentionsSHA([]multicaComment{{AuthorType: "agent", Content: "abc123"}}, "abc123") {
		t.Error("expected SHA shorter than 7 chars to return false")
	}
}

func TestAgentAlreadyChecked(t *testing.T) {
	headSHA := "de265a750e6f51f6b580774a7d20d9cf362b5e35"
	activityAt := signalBase
	nonCodeTrigger := reReviewTrigger{
		Reason:     "author-comment",
		Key:        headSHA + "@" + activityAt.UTC().Format(time.RFC3339),
		ActivityAt: activityAt,
	}

	tests := []struct {
		name     string
		trigger  reReviewTrigger
		comments []multicaComment
		want     bool
	}{
		{
			name:    "non-code trigger ignores older agent comment mentioning same headSHA",
			trigger: nonCodeTrigger,
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Reviewed at " + headSHA, CreatedAt: activityAt.Add(-24 * time.Hour)},
			},
			want: false,
		},
		{
			name:    "non-code trigger ignores member comment after activityAt",
			trigger: nonCodeTrigger,
			comments: []multicaComment{
				{AuthorType: "member", Content: "looks updated", CreatedAt: activityAt.Add(time.Minute)},
			},
			want: false,
		},
		{
			name:    "non-code trigger matches agent comment after activityAt",
			trigger: nonCodeTrigger,
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Re-reviewed description and proof.", CreatedAt: activityAt.Add(time.Minute)},
			},
			want: true,
		},
		{
			name:    "new-commit trigger still checks SHA mention",
			trigger: reReviewTrigger{Reason: "new-commit", Key: headSHA, HasNewCommit: true},
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Reviewed at " + headSHA[:8], CreatedAt: activityAt.Add(-time.Hour)},
			},
			want: true,
		},
		{
			name:    "combined trigger (#6623): agent reviewed headSHA before author comment returns false",
			trigger: reReviewTrigger{Reason: "new-commit+author-comment", Key: nonCodeTrigger.Key, HasNewCommit: true, ActivityAt: activityAt},
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Rechecked at " + headSHA, CreatedAt: activityAt.Add(-7 * time.Minute)},
			},
			want: false,
		},
		{
			name:    "combined trigger (reverse order): agent comment after activityAt without headSHA returns false",
			trigger: reReviewTrigger{Reason: "new-commit+author-comment", Key: nonCodeTrigger.Key, HasNewCommit: true, ActivityAt: activityAt},
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Re-checked old commit.", CreatedAt: activityAt.Add(time.Minute)},
			},
			want: false,
		},
		{
			name:    "combined trigger satisfied when SHA mentioned and agent comment after activityAt",
			trigger: reReviewTrigger{Reason: "new-commit+author-comment", Key: nonCodeTrigger.Key, HasNewCommit: true, ActivityAt: activityAt},
			comments: []multicaComment{
				{AuthorType: "agent", Content: "Rechecked at " + headSHA, CreatedAt: activityAt.Add(time.Minute)},
			},
			want: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := agentAlreadyChecked(tc.comments, headSHA, tc.trigger, time.Time{}); got != tc.want {
				t.Errorf("agentAlreadyChecked() = %v, want %v", got, tc.want)
			}
		})
	}
	t.Run("CIGreen trigger requires agent comment after minAgentAt", func(t *testing.T) {
		ciTrigger := reReviewTrigger{Reason: "new-commit+ci-green", Key: headSHA + ":ci-green", HasNewCommit: true, CIGreen: true}
		sentAt := activityAt.Add(10 * time.Minute)
		oldComments := []multicaComment{{AuthorType: "agent", Content: "Checked " + headSHA + ", CI pending", CreatedAt: activityAt}}
		newComments := append(oldComments, multicaComment{AuthorType: "agent", Content: "Rechecked after CI green", CreatedAt: sentAt.Add(time.Minute)})
		if agentAlreadyChecked(oldComments, headSHA, ciTrigger, time.Time{}) {
			t.Error("expected false before :ci-green is sent (zero minAgentAt)")
		}
		if agentAlreadyChecked(oldComments, headSHA, ciTrigger, sentAt) {
			t.Error("expected false when only pre-send agent comment exists")
		}
		if !agentAlreadyChecked(newComments, headSHA, ciTrigger, sentAt) {
			t.Error("expected true when agent comment landed after minAgentAt and headSHA was mentioned")
		}
	})
}

func TestUpgradeTriggerForCIGreen(t *testing.T) {
	base := signalBase
	oldSHA := "1111111111111111111111111111111111111111"
	newSHA := "2222222222222222222222222222222222222222"
	baseTrigger := reReviewTrigger{Reason: "new-commit", Key: newSHA, HasNewCommit: true, LastReviewCommit: oldSHA}

	tests := []struct {
		name        string
		pr          PullRequestDetail
		stored      StoredPRState
		wantKey     string
		wantCIGreen bool
	}{
		{
			name:        "PENDING to SUCCESS without review on head upgrades",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested, Conversation: []CommentEvent{{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: oldSHA}}},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "PENDING"},
			wantKey:     newSHA + ":ci-green",
			wantCIGreen: true,
		},
		{
			name:        "EXPECTED to SUCCESS upgrades",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "EXPECTED"},
			wantKey:     newSHA + ":ci-green",
			wantCIGreen: true,
		},
		{
			name:        "NONE to SUCCESS upgrades",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "NONE"},
			wantKey:     newSHA + ":ci-green",
			wantCIGreen: true,
		},
		{
			name:        "empty stored CI state (pre-migration) does not upgrade",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: ""},
			wantKey:     newSHA,
			wantCIGreen: false,
		},
		{
			name:        "FAILURE stored CI state does not upgrade",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "FAILURE"},
			wantKey:     newSHA,
			wantCIGreen: false,
		},
		{
			name:        "SUCCESS stored CI state does not upgrade",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "SUCCESS"},
			wantKey:     newSHA,
			wantCIGreen: false,
		},
		{
			name:        "formal team review already on head does not upgrade",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested, Conversation: []CommentEvent{{Login: "matthyx", At: base, State: reviewChangesRequested, CommitOID: newSHA}}},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "PENDING"},
			wantKey:     newSHA,
			wantCIGreen: false,
		},
		{
			name:        "APPROVED PR does not upgrade",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewApproved},
			stored:      StoredPRState{LastReReviewKey: newSHA, LastReReviewCIState: "PENDING"},
			wantKey:     newSHA,
			wantCIGreen: false,
		},
		{
			name:        "already-sent ci-green key is preserved",
			pr:          PullRequestDetail{HeadRefOid: newSHA, CIState: "SUCCESS", ReviewDecision: reviewChangesRequested},
			stored:      StoredPRState{LastReReviewKey: newSHA + ":ci-green", LastReReviewCIState: "PENDING"},
			wantKey:     newSHA + ":ci-green",
			wantCIGreen: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := upgradeTriggerForCIGreen(tc.pr, tc.stored, baseTrigger, myTeam)
			if got.Key != tc.wantKey || got.CIGreen != tc.wantCIGreen {
				t.Errorf("upgradeTriggerForCIGreen() = (%q, ciGreen=%v), want (%q, ciGreen=%v)", got.Key, got.CIGreen, tc.wantKey, tc.wantCIGreen)
			}
		})
	}
}

func TestMulticaReReviewCLI(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "invocations.log")
	t.Setenv("MULTICA_LOG", logFile)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	script := `#!/bin/sh
printf '%s\t' "$@" >> "$MULTICA_LOG"
printf '\n' >> "$MULTICA_LOG"
case "$1 $2 $3" in
  "issue search "*)
    echo "warning on stderr" >&2
    printf '{"issues":[{"id":"iss-1","identifier":"KUB-1","title":"kubescape 6889","status":"in_review","created_at":"2026-12-16T10:00:00Z","updated_at":"2026-12-16T12:00:00Z","metadata":{}}]}'
    ;;
  "issue get "*)
    printf '{"id":"iss-1","identifier":"KUB-1","title":"kubescape 6889","status":"in_review","created_at":"2026-12-16T10:00:00Z","updated_at":"2026-12-16T12:00:00Z","metadata":{"triage_last_rereview_sha":"oldsha"}}'
    ;;
  "issue runs iss-empty")
    printf '[]'
    ;;
  "issue runs iss-busy")
    printf '[{"id":"run-1"}]'
    ;;
  "issue comment list")
    printf '[{"id":"c-1","author_type":"agent","content":"Reviewed at oldsha1","created_at":"2026-12-16T11:00:00Z"}]'
    ;;
  "issue comment add"|"issue metadata set")
    printf '{"ok":true}'
    ;;
  *)
    echo "unexpected command: $*" >&2
    exit 1
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "multica"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	client := NewRealMulticaClient()

	issues, err := client.SearchIssues(t.Context(), "kubescape 6889")
	if err != nil {
		t.Fatalf("SearchIssues() error = %v", err)
	}
	if len(issues) != 1 || issues[0].ID != "iss-1" || issues[0].Identifier != "KUB-1" {
		t.Fatalf("unexpected search issues: %+v", issues)
	}

	gotIssue, err := client.GetIssue(t.Context(), "iss-1")
	if err != nil {
		t.Fatalf("GetIssue() error = %v", err)
	}
	if gotIssue.ID != "iss-1" || gotIssue.Metadata[multicaReReviewMetaKey] != "oldsha" {
		t.Fatalf("unexpected GetIssue result: %+v", gotIssue)
	}

	busy, err := client.HasActiveRuns(t.Context(), "iss-empty")
	if err != nil || busy {
		t.Fatalf("HasActiveRuns(iss-empty) = (%v, %v), want (false, nil)", busy, err)
	}
	busy, err = client.HasActiveRuns(t.Context(), "iss-busy")
	if err != nil || !busy {
		t.Fatalf("HasActiveRuns(iss-busy) = (%v, %v), want (true, nil)", busy, err)
	}

	comments, err := client.ListComments(t.Context(), "iss-1")
	if err != nil || len(comments) != 1 || comments[0].AuthorType != "agent" {
		t.Fatalf("unexpected comments: %+v, err=%v", comments, err)
	}

	if err := client.AddComment(t.Context(), "iss-1", multicaReReviewComment, "triage-rereview-newsha"); err != nil {
		t.Fatalf("AddComment() error = %v", err)
	}
	if err := client.SetMetadata(t.Context(), "iss-1", multicaReReviewMetaKey, "newsha"); err != nil {
		t.Fatalf("SetMetadata() error = %v", err)
	}

	logged, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(logged), "\n"), "\n")
	wantLines := []string{
		"issue\tsearch\tkubescape 6889\t--include-closed\t--output\tjson\t--limit\t20\t",
		"issue\tget\tiss-1\t--output\tjson\t",
		"issue\truns\tiss-empty\t--active\t--output\tjson\t",
		"issue\truns\tiss-busy\t--active\t--output\tjson\t",
		"issue\tcomment\tlist\tiss-1\t--output\tjson\t",
		"issue\tcomment\tadd\tiss-1\t--content\tcheck again\t--idempotency-key\ttriage-rereview-newsha\t",
		"issue\tmetadata\tset\tiss-1\t--key\ttriage_last_rereview_sha\t--type\tstring\t--value\tnewsha\t",
	}
	if !slices.Equal(lines, wantLines) {
		t.Fatalf("CLI invocations mismatch:\ngot:\n%s\nwant:\n%s", strings.Join(lines, "\n"), strings.Join(wantLines, "\n"))
	}
}

func TestComputeContributorPRSlots(t *testing.T) {
	base := signalBase
	prs := map[string]PullRequestDetail{
		// Alice: 6 open PRs across two repos, including a draft and a conflicting PR.
		"https://github.com/kubescape/repo-a/pull/1": {URL: "https://github.com/kubescape/repo-a/pull/1", Author: "alice", CreatedAt: base},
		"https://github.com/kubescape/repo-b/pull/2": {URL: "https://github.com/kubescape/repo-b/pull/2", Author: "alice", CreatedAt: base.Add(time.Hour), IsDraft: true},
		"https://github.com/kubescape/repo-a/pull/3": {URL: "https://github.com/kubescape/repo-a/pull/3", Author: "alice", CreatedAt: base.Add(2 * time.Hour), Mergeable: mergeableConflicting},
		// Tie on CreatedAt broken by URL ascending.
		"https://github.com/kubescape/repo-b/pull/5": {URL: "https://github.com/kubescape/repo-b/pull/5", Author: "alice", CreatedAt: base.Add(3 * time.Hour)},
		"https://github.com/kubescape/repo-a/pull/4": {URL: "https://github.com/kubescape/repo-a/pull/4", Author: "alice", CreatedAt: base.Add(3 * time.Hour)},
		"https://github.com/kubescape/repo-b/pull/6": {URL: "https://github.com/kubescape/repo-b/pull/6", Author: "alice", CreatedAt: base.Add(4 * time.Hour)},
		// Excluded authors.
		"https://github.com/kubescape/repo-a/pull/10": {URL: "https://github.com/kubescape/repo-a/pull/10", Author: "matthyx", CreatedAt: base},
		"https://github.com/kubescape/repo-a/pull/11": {URL: "https://github.com/kubescape/repo-a/pull/11", Author: "service-acct", AuthorIsBot: true, CreatedAt: base},
		"https://github.com/kubescape/repo-a/pull/12": {URL: "https://github.com/kubescape/repo-a/pull/12", Author: "dependabot[bot]", CreatedAt: base},
		"https://github.com/kubescape/repo-a/pull/13": {URL: "https://github.com/kubescape/repo-a/pull/13", Author: "", CreatedAt: base},
		"https://github.com/kubescape/repo-a/pull/14": {URL: "https://github.com/kubescape/repo-a/pull/14", Author: "alice", CreatedAt: base.Add(-time.Hour), Labels: []Label{{Name: labelManualReview}}},
	}

	slots := computeContributorPRSlots(prs, myTeam)
	if len(slots) != 6 {
		t.Fatalf("len(slots) = %d, want 6: %+v", len(slots), slots)
	}

	wantOrder := []string{
		"https://github.com/kubescape/repo-a/pull/1",
		"https://github.com/kubescape/repo-b/pull/2",
		"https://github.com/kubescape/repo-a/pull/3",
		"https://github.com/kubescape/repo-a/pull/4",
		"https://github.com/kubescape/repo-b/pull/5",
		"https://github.com/kubescape/repo-b/pull/6",
	}
	for wantRank, u := range wantOrder {
		got, ok := slots[u]
		if !ok || got.Rank != wantRank || got.Total != 6 {
			t.Errorf("slots[%s] = (%+v, %v), want Rank=%d Total=6", u, got, ok, wantRank)
		}
	}
	for _, excluded := range []string{
		"https://github.com/kubescape/repo-a/pull/10",
		"https://github.com/kubescape/repo-a/pull/11",
		"https://github.com/kubescape/repo-a/pull/12",
		"https://github.com/kubescape/repo-a/pull/13",
		"https://github.com/kubescape/repo-a/pull/14",
	} {
		if _, ok := slots[excluded]; ok {
			t.Errorf("expected %s to be excluded from contributor slots", excluded)
		}
	}
}

func TestFormatPRLimitComment(t *testing.T) {
	body := formatPRLimitComment(7, 5)
	for _, want := range []string{
		prLimitCommentMarker,
		"**7 open pull requests**",
		"**5 open PRs**",
		"**5 or fewer**",
		"#kubescape-dev",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("formatPRLimitComment() missing %q:\n%s", want, body)
		}
	}
}
