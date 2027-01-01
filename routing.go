package main

import (
	"slices"
	"strings"
	"time"
)

const (
	statusFieldName       = "Status"
	statusToArchive       = "To Archive"
	statusWaitingOnAuthor = "Waiting on Author"
	statusNeedsReviewer   = "Needs Reviewer"

	// mergeableConflicting is the one MergeableState that means the author must
	// act. MERGEABLE, UNKNOWN and "" are treated as absence of signal.
	mergeableConflicting = "CONFLICTING"
	mergeableMergeable   = "MERGEABLE"
	// reviewChangesRequested is both a Review.state and a reviewDecision value.
	reviewChangesRequested = "CHANGES_REQUESTED"
	// reviewApproved is a reviewDecision value.
	reviewApproved = "APPROVED"

	// reason* are the routing reasons routeTargetWithContext can return. They
	// exist so the printed line and the counter switch cannot drift apart by a typo.
	reasonPRLimitHeld       = "pr-limit-held"
	reasonMergeConflict     = "merge-conflict"
	reasonChangesRequested  = "changes-requested"
	reasonReReviewedBlocked = "rereviewed-still-blocked"
	reasonApproved          = "approved"
	reasonLastCommenter     = "last-commenter"

	labelNeedsRebase  = "needs-rebase"
	labelManualReview = "manual-review"
)

// Label represents a GitHub label attached to an item or repository.
type Label struct {
	ID   string
	Name string
}

// routableStatuses are the only current statuses the routing rule may overwrite.
// "To Archive" is deliberately absent: a human can park an open PR there to mean
// "stop showing me this", and routing must not yank it back out.
var routableStatuses = []string{"", statusWaitingOnAuthor, statusNeedsReviewer}

// CommentEvent is one conversation event, already stripped of GraphQL shapes.
type CommentEvent struct {
	Login     string
	IsBot     bool
	At        time.Time // comment createdAt / review submittedAt
	State     string    // review state ("" for issue comments)
	CommitOID string    // reviewed commit SHA ("" for issue comments or GC'd commits)
}

type PullRequestDetail struct {
	ID             string
	URL            string
	Title          string
	Repository     string
	Author               string
	AuthorIsBot          bool
	CreatedAt            time.Time
	IsDraft              bool
	UpdatedAt            time.Time
	ReviewDecision       string
	CIState              string
	Conversation         []CommentEvent // oldest first
	Mergeable            string         // MergeableState: "MERGEABLE" | "CONFLICTING" | "UNKNOWN" | ""
	HeadRefOid           string         // SHA of the PR's current head commit
	LastCommitAt         time.Time      // committedDate of the PR tip commit; zero when absent
	LastAuthorBodyEditAt time.Time      // newest PR body edit by pr.Author as a human user; zero when absent
	HasPRLimitComment    bool           // true when a comment contains prLimitCommentMarker
	Labels               []Label
}

func (pr PullRequestDetail) HasLabel(name string) bool {
	for _, l := range pr.Labels {
		if l.Name == name {
			return true
		}
	}
	return false
}

func (pr PullRequestDetail) LabelID(name string) string {
	for _, l := range pr.Labels {
		if l.Name == name {
			return l.ID
		}
	}
	return ""
}

// managedStatuses are the status names this tool knows how to set.
var managedStatuses = []string{statusToArchive, statusWaitingOnAuthor, statusNeedsReviewer}

// botLogins are actors whose comments never count as a human reply. This is
// secondary to the __typename check and only catches human-typed service accounts.
var botLogins = map[string]struct{}{
	"dependabot": {}, "github-actions": {}, "codecov": {},
	"renovate": {}, "sonarcloud": {}, "copilot-pull-request-reviewer": {},
	"coderabbitai": {},
}

func isBotLogin(login string) bool {
	if _, ok := botLogins[login]; ok {
		return true
	}
	return strings.HasSuffix(login, "[bot]")
}

// classifyReviewStatus returns the target column name for a PR given its
// chronological (oldest first) conversation, or "" when no move applies.
func classifyReviewStatus(events []CommentEvent, team []string) string {
	var humans []CommentEvent
	for _, e := range events {
		if e.IsBot || isBotLogin(e.Login) {
			continue
		}
		humans = append(humans, e)
	}
	if len(humans) == 0 {
		return ""
	}
	if slices.Contains(team, humans[len(humans)-1].Login) {
		return statusWaitingOnAuthor
	}
	// a team member participated and someone else spoke last, so the team was replied to.
	if slices.ContainsFunc(humans, func(e CommentEvent) bool { return slices.Contains(team, e.Login) }) {
		return statusNeedsReviewer
	}
	return ""
}

// newestChangeRequestAt returns the time of the newest non-bot CHANGES_REQUESTED
// review in the conversation, and whether one was found. It is generic over the
// reviewer: any human reviewer's change request counts, not just team members', so
// this function never references myTeam. It scans the whole slice rather than
// assuming the caller sorted it.
func newestChangeRequestAt(events []CommentEvent) (time.Time, bool) {
	var newest time.Time
	found := false
	for _, e := range events {
		if e.IsBot || isBotLogin(e.Login) {
			continue
		}
		if e.State != reviewChangesRequested {
			continue
		}
		if !found || e.At.After(newest) {
			newest = e.At
			found = true
		}
	}
	return newest, found
}

// changesRequestedOutstanding reports whether the PR carries a change request that
// the author has not yet addressed, per fork D3: addressed means either a commit
// newer than the newest change request, or an event from the PR author after it.
func changesRequestedOutstanding(pr PullRequestDetail) bool {
	// GitHub's aggregate is the gate; nothing else can turn the pin on.
	if pr.ReviewDecision != reviewChangesRequested {
		return false
	}
	at, ok := newestChangeRequestAt(pr.Conversation)
	if !ok {
		// Window miss: reviewDecision says CHANGES_REQUESTED but no human change
		// request is visible in the fetched window (full window / bot-only change
		// request / all-dismissed). Pin conservatively.
		return true
	}
	// D1: addressed by a push. The tip commit counts as an author action
	// regardless of who actually committed it - a known-false simplification
	// (kubescape/node-agent#808 has a tip commit by the reviewer). A false
	// "addressed" only costs the new protection: routeTarget's P4 then returns
	// classifyReviewStatus's own unmodified answer. A commit-authorship filter
	// is a deliberate follow-up, not a v2 clause.
	if !pr.LastCommitAt.IsZero() && pr.LastCommitAt.After(at) {
		return false
	}
	// D2: addressed by a reply from the PR author.
	for _, e := range pr.Conversation {
		if !e.IsBot && !isBotLogin(e.Login) && e.Login == pr.Author && e.At.After(at) {
			return false
		}
	}
	return true
}

// routeContext carries cross-PR / durable-store signals evaluated by
// routeTargetWithContext alongside PullRequestDetail.
type routeContext struct {
	PRLimitHeld       bool // held over 5-PR cap with no formal myTeam review
	ReReviewCompleted bool // Multica confirmed re-review completed for current trigger
}

// isConflicting reports whether pr has a merge conflict. When GitHub returns
// UNKNOWN or "" on a cold query, the durable needs-rebase label acts as the
// conflict cache; MERGEABLE always clears the signal.
func isConflicting(pr PullRequestDetail) bool {
	return pr.Mergeable == mergeableConflicting || (pr.Mergeable != mergeableMergeable && pr.HasLabel(labelNeedsRebase))
}

// isCIPending reports whether GitHub reports CI checks as still pending.
// Empty CIState ("") is deliberately not pending so repos without checks work.
func isCIPending(ciState string) bool {
	return ciState == "PENDING" || ciState == "EXPECTED"
}

// isApprovedAtHead reports whether pr is approved by a team member for its
// current head commit. When HeadRefOid is empty (minimal unit fixtures), only
// the review decision and latest team review state are checked.
func isApprovedAtHead(pr PullRequestDetail, team []string) bool {
	if pr.ReviewDecision != reviewApproved {
		return false
	}
	lastRev, found := latestTeamReview(pr.Conversation, team)
	if !found || lastRev.State != reviewApproved {
		return false
	}
	if pr.HeadRefOid == "" {
		return true
	}
	return lastRev.CommitOID == pr.HeadRefOid
}

// isPRHeldByLimit reports whether pr is currently held back under the org-wide
// open-PR cap with no formal review from team.
func isPRHeldByLimit(pr PullRequestDetail, stored StoredPRState, slot contributorPRSlot, capped bool, team []string) bool {
	if !capped || skipMulticaReview(pr, team) {
		return false
	}
	if _, hasRev := latestTeamReview(pr.Conversation, team); hasRev {
		return false
	}
	hasLimit := pr.HasPRLimitComment || !stored.PRLimitCommentedAt.IsZero()
	return hasLimit && slot.Total > maxOpenPRsPerContributor
}

// routeTarget decides the column an open PR belongs in and why using only the
// PR's own fields (no cross-PR cap or durable re-review state).
func routeTarget(pr PullRequestDetail, team []string) (string, string) {
	return routeTargetWithContext(pr, team, routeContext{})
}

// routeTargetWithContext decides the column an open PR belongs in and why,
// applying the signal precedence: cap-held (P0), last-commenter gate (P1),
// merge conflict (P2), outstanding change request (P3), completed silent
// re-review (P3b), approved at head (P3c), then last-commenter (P4).
// All overrides can only direct a move toward "Waiting on Author"; none can
// create a "Needs Reviewer" verdict the last-commenter rule did not produce.
// Returns ("", "") when no move applies.
func routeTargetWithContext(pr PullRequestDetail, team []string, rc routeContext) (string, string) {
	// P0: cap-held PRs wait on the author to drop open PRs to <= 5. This is an
	// explicit exception to the P1 gate (still monotonic toward Waiting on Author).
	if rc.PRLimitHeld {
		return statusWaitingOnAuthor, reasonPRLimitHeld
	}
	// P1: last-commenter gate. No non-cap signal may create a routing candidate
	// the last-commenter rule did not already produce.
	target := classifyReviewStatus(pr.Conversation, team)
	if target == "" {
		return "", ""
	}
	// P2: a merge conflict is a machine-verifiable fact, so it outranks P3 and
	// owns the printed reason when both hold. needs-rebase bridges UNKNOWN.
	if isConflicting(pr) {
		return statusWaitingOnAuthor, reasonMergeConflict
	}
	// P3: an outstanding change request the author has not addressed.
	if changesRequestedOutstanding(pr) {
		return statusWaitingOnAuthor, reasonChangesRequested
	}
	// P3b: a Multica re-review confirmed complete for the current trigger while
	// GitHub still reports CHANGES_REQUESTED (and CI is not pending).
	if target == statusNeedsReviewer && pr.ReviewDecision == reviewChangesRequested && rc.ReReviewCompleted && !isCIPending(pr.CIState) {
		return statusWaitingOnAuthor, reasonReReviewedBlocked
	}
	// P3c: already approved by the team at the current head commit; keep author
	// replies from pulling it back into Needs Reviewer.
	if target == statusNeedsReviewer && isApprovedAtHead(pr, team) {
		return statusWaitingOnAuthor, reasonApproved
	}
	// P4: the structural safety net. Whenever an override fails to fire for any
	// reason, the answer is classifyReviewStatus's own, unchanged.
	return target, reasonLastCommenter
}
