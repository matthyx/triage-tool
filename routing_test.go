package main

import (
	"fmt"
	"testing"
	"time"
)

func TestChangesRequestedOutstanding(t *testing.T) {
	base := signalBase
	tests := []struct {
		name string
		pr   PullRequestDetail
		want bool
	}{
		{
			name: "review decision is not CHANGES_REQUESTED",
			pr: PullRequestDetail{Author: "author", ReviewDecision: "APPROVED",
				Conversation: []CommentEvent{cr(base, "matthyx")}},
			want: false,
		},
		{
			name: "change request with nothing after it",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx")}},
			want: true,
		},
		{
			name: "addressed by a later commit",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx")}, LastCommitAt: base.Add(time.Hour)},
			want: false,
		},
		{
			name: "addressed by a later author comment",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx"), at(base.Add(time.Hour), "author")}},
			want: false,
		},
		{
			// The reported G2 gap: a third party speaking last must not read as
			// the author having addressed anything.
			name: "later comment by a non-author human",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx"), at(base.Add(time.Hour), "thirdparty")}},
			want: true,
		},
		{
			name: "later comment by a bot",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx"), botAt(base.Add(time.Hour), "coderabbitai")}},
			want: true,
		},
		{
			name: "author comment predates the change request",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{at(base.Add(-time.Hour), "author"), cr(base, "matthyx")}},
			want: true,
		},
		{
			// Only the older of two change requests is addressed, so the newer
			// one still stands. Also proves the newest is the one compared.
			name: "two change requests, only the older is addressed",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{
					cr(base.Add(-2*time.Hour), "matthyx"),
					at(base.Add(-time.Hour), "author"),
					cr(base, "matthyx"),
				}},
			want: true,
		},
		{
			// Path (i): the change request fell outside the fetched window.
			name: "change request absent from the conversation window",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{at(base, "thirdparty")}},
			want: true,
		},
		{
			// Path (ii): the only change request came from a bot reviewer.
			name: "bot-only change request, review decision still CHANGES_REQUESTED",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{{Login: "coderabbitai", IsBot: true, At: base, State: reviewChangesRequested}}},
			want: true,
		},
		{
			name: "zero LastCommitAt falls through to the author-reply check",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx")}, LastCommitAt: time.Time{}},
			want: true,
		},
		{
			// Reviewer-generic: the change request is dakshhhhh16's, not
			// matthyx's, and must fire identically. Exhibit kubescape#2608.
			name: "change request by a non-matthyx human reviewer",
			pr: PullRequestDetail{Author: "author", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "dakshhhhh16"), at(base.Add(time.Hour), "thirdparty")}},
			want: true,
		},
		{
			// A18, pinned as documented current behaviour: the tip commit counts
			// as an author action even when the committer is someone else - live
			// exhibit kubescape/node-agent#808, where the reviewer pushed. A
			// future commit-authorship filter must consciously flip this row.
			name: "later commit whose committer is not the PR author still reads as addressed",
			pr: PullRequestDetail{Author: "entlein", ReviewDecision: reviewChangesRequested,
				Conversation: []CommentEvent{cr(base, "matthyx")}, LastCommitAt: base.Add(720 * time.Hour)},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := changesRequestedOutstanding(tc.pr); got != tc.want {
				t.Errorf("changesRequestedOutstanding() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRouteTarget(t *testing.T) {
	base := signalBase
	// needsReviewerConv classifies as "Needs Reviewer": me spoke, someone else
	// spoke last. waitingConv classifies as "Waiting on Author": me spoke last.
	needsReviewerConv := []CommentEvent{at(base.Add(-2*time.Hour), "matthyx"), at(base.Add(-time.Hour), "author")}
	waitingConv := []CommentEvent{at(base.Add(-2*time.Hour), "author"), at(base.Add(-time.Hour), "matthyx")}
	// noneConv never mentions me, so classifyReviewStatus returns "".
	noneConv := []CommentEvent{at(base.Add(-2*time.Hour), "author"), at(base.Add(-time.Hour), "thirdparty")}
	// crConv classifies as "Needs Reviewer" AND carries an outstanding change
	// request: me spoke, submitted the change request at base, and a third party
	// (not the PR author, so D2 cannot fire) spoke last. The change request must
	// not be the final event, or me would be the last speaker and the classifier
	// would say "Waiting on Author" instead.
	crConv := []CommentEvent{
		at(base.Add(-2*time.Hour), "matthyx"),
		cr(base, "matthyx"),
		at(base.Add(time.Hour), "thirdparty"),
	}
	// crNoneConv carries the same outstanding change request but from a reviewer
	// who is not me, and me never appears - so the classifier returns "" and P1
	// must gate before the change-request override can fire.
	crNoneConv := []CommentEvent{
		at(base.Add(-2*time.Hour), "author"),
		cr(base, "reviewer"),
		at(base.Add(time.Hour), "thirdparty"),
	}

	tests := []struct {
		name       string
		pr         PullRequestDetail
		team       []string
		wantTarget string
		wantReason string
	}{
		{
			name:       "no classifier verdict plus conflict stays inert",
			pr:         PullRequestDetail{Author: "author", Conversation: noneConv, Mergeable: mergeableConflicting},
			wantTarget: "", wantReason: "",
		},
		{
			name: "no classifier verdict plus outstanding change request stays inert",
			pr: PullRequestDetail{Author: "author", Conversation: crNoneConv,
				ReviewDecision: reviewChangesRequested},
			wantTarget: "", wantReason: "",
		},
		{
			name:       "needs reviewer overridden by merge conflict",
			pr:         PullRequestDetail{Author: "author", Conversation: needsReviewerConv, Mergeable: mergeableConflicting},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonMergeConflict,
		},
		{
			name: "needs reviewer overridden by outstanding change request",
			pr: PullRequestDetail{Author: "author", Conversation: crConv,
				ReviewDecision: reviewChangesRequested},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonChangesRequested,
		},
		{
			name: "conflict outranks change request",
			pr: PullRequestDetail{Author: "author", Conversation: crConv,
				ReviewDecision: reviewChangesRequested, Mergeable: mergeableConflicting},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonMergeConflict,
		},
		{
			name:       "unknown mergeable is no signal",
			pr:         PullRequestDetail{Author: "author", Conversation: needsReviewerConv, Mergeable: "UNKNOWN"},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			name:       "empty mergeable is no signal",
			pr:         PullRequestDetail{Author: "author", Conversation: needsReviewerConv},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			name: "change request addressed by a commit",
			pr: PullRequestDetail{Author: "author", Conversation: crConv,
				ReviewDecision: reviewChangesRequested, LastCommitAt: base.Add(2 * time.Hour)},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			// Same column as the classifier would give, different reason: the
			// reason is load-bearing information, not decoration.
			name:       "waiting on author with a merge conflict reports the conflict",
			pr:         PullRequestDetail{Author: "author", Conversation: waitingConv, Mergeable: mergeableConflicting},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonMergeConflict,
		},
		{
			name:       "waiting on author with no signals",
			pr:         PullRequestDetail{Author: "author", Conversation: waitingConv},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonLastCommenter,
		},
		{
			name: "own PR follows standard conflict and last-commenter precedence",
			pr: PullRequestDetail{Author: "matthyx", Conversation: needsReviewerConv,
				ReviewDecision: reviewChangesRequested, Mergeable: mergeableConflicting},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonMergeConflict,
		},
		{
			name:       "own PR with no conversation is not routed",
			pr:         PullRequestDetail{Author: "matthyx"},
			wantTarget: "", wantReason: "",
		},
		{
			name:       "own PR by another team member follows last-commenter",
			pr:         PullRequestDetail{Author: "alice", Conversation: needsReviewerConv},
			team:       []string{"matthyx", "alice"},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			name:       "draft PR is routed by last-commenter",
			pr:         PullRequestDetail{Author: "author", IsDraft: true, Conversation: waitingConv},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonLastCommenter,
		},
		{
			name:       "approved PR is routed by last-commenter",
			pr:         PullRequestDetail{Author: "author", ReviewDecision: reviewApproved, Conversation: needsReviewerConv},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			team := tc.team
			if team == nil {
				team = myTeam
			}
			target, reason := routeTarget(tc.pr, team)
			if target != tc.wantTarget || reason != tc.wantReason {
				t.Errorf("routeTarget() = (%q, %q), want (%q, %q)", target, reason, tc.wantTarget, tc.wantReason)
			}
		})
	}
}

// TestRouteTargetMonotonicity walks the full 6x4x4x3 = 288-case cross-product of
// conversation shape, ReviewDecision, Mergeable and LastCommitAt, and asserts
// that routeTarget can only ever withhold a move or redirect one toward
// "Waiting on Author".
//
// Read a green run correctly: the property is TRUE BY CONSTRUCTION today. P1
// short-circuits on an empty classifier verdict before any override can fire, so
// passing proves the code matches the design - it does not prove the design was
// discovered to be correct, and it is not evidence that monotonicity is a subtle
// emergent fact. The test's real value is as a regression guard against future
// edits to routeTarget: the moment someone adds a signal above P1, or an
// override that can return "Needs Reviewer", this fails loudly instead of the
// change reaching the board.
func TestRouteTargetMonotonicity(t *testing.T) {
	base := signalBase
	before := base.Add(-time.Hour)
	after := base.Add(time.Hour)

	// Every shape is built off the same base so before/after is exact. Where a
	// CHANGES_REQUESTED review is present it sits exactly at base.
	conversations := map[string][]CommentEvent{
		"empty":                 {},
		"bot-only":              {botAt(before, "coderabbitai"), botAt(after, "dependabot")},
		"me-last":               {at(before, "author"), cr(base, "matthyx")},
		"other-last-me-present": {at(before, "matthyx"), cr(base, "reviewer"), at(after, "thirdparty")},
		"other-last-me-absent":  {cr(base, "reviewer"), at(after, "thirdparty")},
		"author-last":           {at(before, "matthyx"), cr(base, "reviewer"), at(after, "author")},
	}
	convNames := []string{"empty", "bot-only", "me-last", "other-last-me-present", "other-last-me-absent", "author-last"}
	decisions := []string{"", "APPROVED", "CHANGES_REQUESTED", "REVIEW_REQUIRED"}
	mergeables := []string{"", "MERGEABLE", "CONFLICTING", "UNKNOWN"}
	commitTimes := map[string]time.Time{"zero": {}, "before-CR": before, "after-CR": after}
	commitNames := []string{"zero", "before-CR", "after-CR"}

	cases := 0
	for _, cn := range convNames {
		for _, decision := range decisions {
			for _, mergeable := range mergeables {
				for _, tn := range commitNames {
					cases++
					pr := PullRequestDetail{
						Author:         "author",
						Conversation:   conversations[cn],
						ReviewDecision: decision,
						Mergeable:      mergeable,
						LastCommitAt:   commitTimes[tn],
					}
					got, reason := routeTarget(pr, myTeam)
					want := classifyReviewStatus(pr.Conversation, myTeam)
					desc := fmt.Sprintf("conv=%s decision=%q mergeable=%q commit=%s", cn, decision, mergeable, tn)

					// 2. No candidate is created.
					if got != "" && want == "" {
						t.Errorf("%s: routeTarget created a candidate %q the classifier did not", desc, got)
					}
					// 3. No new "Needs Reviewer".
					if got == statusNeedsReviewer && want != statusNeedsReviewer {
						t.Errorf("%s: routeTarget produced %q but the classifier said %q", desc, got, want)
					}
					// 4. The only permitted redirection is toward "Waiting on Author".
					if got != "" && got != want && got != statusWaitingOnAuthor {
						t.Errorf("%s: routeTarget redirected %q -> %q, which is not toward %q", desc, want, got, statusWaitingOnAuthor)
					}
					// 5. The reason is one of the three consts, and is "" exactly
					// when the target is "".
					switch reason {
					case reasonMergeConflict, reasonChangesRequested, reasonLastCommenter:
						if got == "" {
							t.Errorf("%s: empty target carried reason %q", desc, reason)
						}
					case "":
						if got != "" {
							t.Errorf("%s: target %q carried an empty reason", desc, got)
						}
					default:
						t.Errorf("%s: unknown reason %q", desc, reason)
					}
				}
			}
		}
	}
	if cases != 288 {
		t.Errorf("expected 288 enumerated cases, walked %d", cases)
	}
}

func TestIsConflicting(t *testing.T) {
	tests := []struct {
		name string
		pr   PullRequestDetail
		want bool
	}{
		{name: "explicit CONFLICTING", pr: PullRequestDetail{Mergeable: mergeableConflicting}, want: true},
		{name: "UNKNOWN with needs-rebase label", pr: PullRequestDetail{Mergeable: "UNKNOWN", Labels: []Label{{Name: labelNeedsRebase}}}, want: true},
		{name: "empty mergeable with needs-rebase label", pr: PullRequestDetail{Labels: []Label{{Name: labelNeedsRebase}}}, want: true},
		{name: "MERGEABLE clears stale needs-rebase label", pr: PullRequestDetail{Mergeable: mergeableMergeable, Labels: []Label{{Name: labelNeedsRebase}}}, want: false},
		{name: "UNKNOWN without label", pr: PullRequestDetail{Mergeable: "UNKNOWN"}, want: false},
		{name: "empty without label", pr: PullRequestDetail{}, want: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isConflicting(tc.pr); got != tc.want {
				t.Errorf("isConflicting() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsApprovedAtHead(t *testing.T) {
	base := signalBase
	shaA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	tests := []struct {
		name string
		pr   PullRequestDetail
		want bool
	}{
		{
			name: "team approved at current head",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				HeadRefOid:     shaA,
				Conversation:   []CommentEvent{{Login: "matthyx", At: base, State: reviewApproved, CommitOID: shaA}},
			},
			want: true,
		},
		{
			name: "new commit pushed after team approval",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				HeadRefOid:     shaB,
				Conversation:   []CommentEvent{{Login: "matthyx", At: base, State: reviewApproved, CommitOID: shaA}},
			},
			want: false,
		},
		{
			name: "GCd review commit OID with non-empty HeadRefOid",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				HeadRefOid:     shaA,
				Conversation:   []CommentEvent{{Login: "matthyx", At: base, State: reviewApproved, CommitOID: ""}},
			},
			want: false,
		},
		{
			name: "non-team approval does not count",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				HeadRefOid:     shaA,
				Conversation:   []CommentEvent{{Login: "external", At: base, State: reviewApproved, CommitOID: shaA}},
			},
			want: false,
		},
		{
			name: "empty HeadRefOid falls back to decision and review state",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				Conversation:   []CommentEvent{{Login: "entlein", At: base, State: reviewApproved}},
			},
			want: true,
		},
		{
			name: "later non-approved team review supersedes older approval",
			pr: PullRequestDetail{
				ReviewDecision: reviewApproved,
				HeadRefOid:     shaA,
				Conversation: []CommentEvent{
					{Login: "matthyx", At: base, State: reviewApproved, CommitOID: shaA},
					{Login: "entlein", At: base.Add(time.Hour), State: reviewChangesRequested, CommitOID: shaA},
				},
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isApprovedAtHead(tc.pr, myTeam); got != tc.want {
				t.Errorf("isApprovedAtHead() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestIsPRHeldByLimit(t *testing.T) {
	base := signalBase
	tests := []struct {
		name   string
		pr     PullRequestDetail
		stored StoredPRState
		slot   contributorPRSlot
		capped bool
		want   bool
	}{
		{
			name:   "held via GitHub marker over cap",
			pr:     PullRequestDetail{Author: "alice", HasPRLimitComment: true},
			slot:   contributorPRSlot{Rank: 5, Total: 6},
			capped: true,
			want:   true,
		},
		{
			name:   "held via durable store over cap",
			pr:     PullRequestDetail{Author: "alice"},
			stored: StoredPRState{PRLimitCommentedAt: base},
			slot:   contributorPRSlot{Rank: 2, Total: 7},
			capped: true,
			want:   true,
		},
		{
			name:   "not held once author total drops to 5",
			pr:     PullRequestDetail{Author: "alice", HasPRLimitComment: true},
			slot:   contributorPRSlot{Rank: 4, Total: 5},
			capped: true,
			want:   false,
		},
		{
			name:   "not held if formal team review exists",
			pr:     PullRequestDetail{Author: "alice", HasPRLimitComment: true, Conversation: []CommentEvent{cr(base, "matthyx")}},
			slot:   contributorPRSlot{Rank: 5, Total: 6},
			capped: true,
			want:   false,
		},
		{
			name:   "not held if not capped",
			pr:     PullRequestDetail{Author: "dependabot[bot]", HasPRLimitComment: true},
			slot:   contributorPRSlot{Rank: 5, Total: 6},
			capped: false,
			want:   false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := isPRHeldByLimit(tc.pr, tc.stored, tc.slot, tc.capped, myTeam); got != tc.want {
				t.Errorf("isPRHeldByLimit() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRouteTargetWithContext(t *testing.T) {
	base := signalBase
	shaA := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	needsReviewerConv := []CommentEvent{at(base, "matthyx"), at(base.Add(time.Hour), "author")}
	waitingConv := []CommentEvent{cr(base, "matthyx"), at(base.Add(time.Hour), "author"), at(base.Add(2*time.Hour), "matthyx")}
	crAddressedConv := []CommentEvent{cr(base, "matthyx"), at(base.Add(time.Hour), "author")}
	approvedAtAConv := []CommentEvent{
		{Login: "matthyx", At: base, State: reviewApproved, CommitOID: shaA},
		at(base.Add(time.Hour), "author"),
	}

	tests := []struct {
		name       string
		pr         PullRequestDetail
		rc         routeContext
		wantTarget string
		wantReason string
	}{
		{
			name:       "cap-held PR with no conversation routes to Waiting on Author",
			pr:         PullRequestDetail{Author: "alice"},
			rc:         routeContext{PRLimitHeld: true},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonPRLimitHeld,
		},
		{
			name:       "needs-rebase label with UNKNOWN mergeable routes to Waiting on Author",
			pr:         PullRequestDetail{Author: "author", Mergeable: "UNKNOWN", Labels: []Label{{Name: labelNeedsRebase}}, Conversation: needsReviewerConv},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonMergeConflict,
		},
		{
			name: "completed silent re-review with CHANGES_REQUESTED routes to Waiting on Author",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewChangesRequested, CIState: "SUCCESS",
				Conversation: crAddressedConv,
			},
			rc:         routeContext{ReReviewCompleted: true},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonReReviewedBlocked,
		},
		{
			name: "completed silent re-review suppressed when CI is PENDING",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewChangesRequested, CIState: "PENDING",
				Conversation: crAddressedConv,
			},
			rc:         routeContext{ReReviewCompleted: true},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			name: "completed silent re-review suppressed when CI is EXPECTED",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewChangesRequested, CIState: "EXPECTED",
				Conversation: crAddressedConv,
			},
			rc:         routeContext{ReReviewCompleted: true},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
		{
			name: "completed re-review does not clobber Waiting on Author last-commenter reason",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewChangesRequested, CIState: "SUCCESS",
				Conversation: waitingConv,
			},
			rc:         routeContext{ReReviewCompleted: true},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonLastCommenter,
		},
		{
			name: "approved at current head with later author comment routes to Waiting on Author",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewApproved, HeadRefOid: shaA,
				Conversation: approvedAtAConv,
			},
			wantTarget: statusWaitingOnAuthor, wantReason: reasonApproved,
		},
		{
			name: "approved on older commit with new head routes to Needs Reviewer",
			pr: PullRequestDetail{
				Author: "author", ReviewDecision: reviewApproved, HeadRefOid: shaB,
				Conversation: approvedAtAConv,
			},
			wantTarget: statusNeedsReviewer, wantReason: reasonLastCommenter,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotTarget, gotReason := routeTargetWithContext(tc.pr, myTeam, tc.rc)
			if gotTarget != tc.wantTarget || gotReason != tc.wantReason {
				t.Errorf("routeTargetWithContext() = (%q, %q), want (%q, %q)", gotTarget, gotReason, tc.wantTarget, tc.wantReason)
			}
			// Guard invariant: no context signal may ever introduce Needs Reviewer.
			baseTarget := classifyReviewStatus(tc.pr.Conversation, myTeam)
			if gotTarget == statusNeedsReviewer && baseTarget != statusNeedsReviewer {
				t.Errorf("routeTargetWithContext() introduced %q when classifier said %q", gotTarget, baseTarget)
			}
			if gotTarget != "" && gotTarget != baseTarget && gotTarget != statusWaitingOnAuthor {
				t.Errorf("routeTargetWithContext() redirected %q -> %q (must only redirect toward Waiting on Author)", baseTarget, gotTarget)
			}
		})
	}
}
