package main

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"time"
)

const (
	multicaReReviewComment   = "check again"
	multicaReReviewMetaKey   = "triage_last_rereview_sha"
	multicaReReviewDryRunEnv = "TRIAGE_REREVIEW_DRY_RUN"
	multicaDryRunEnv         = "TRIAGE_MULTICA_DRY_RUN"
	maxOpenPRsPerContributor = 5
	prLimitCommentMarker     = "<!-- triage-tool:pr-limit -->"
)

type multicaIssue struct {
	ID         string         `json:"id"`
	Identifier string         `json:"identifier"`
	Title      string         `json:"title"`
	Status     string         `json:"status"`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Metadata   map[string]any `json:"metadata"`
}

type multicaComment struct {
	ID         string    `json:"id"`
	AuthorType string    `json:"author_type"`
	Content    string    `json:"content"`
	CreatedAt  time.Time `json:"created_at"`
}

func parsePRRepoAndNumber(urlStr string) (repo string, number string, ok bool) {
	parsedURL, err := url.Parse(urlStr)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(parsedURL.Path, "/")
	if len(parts) < 5 || parts[3] != "pull" {
		return "", "", false
	}
	return parts[2], parts[4], true
}

// MulticaClient abstracts Multica CLI operations used by triage workflows.
type MulticaClient interface {
	CreateIssue(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error)
	SearchIssues(ctx context.Context, query string) ([]multicaIssue, error)
	GetIssue(ctx context.Context, issueID string) (multicaIssue, error)
	HasActiveRuns(ctx context.Context, issueID string) (bool, error)
	ListComments(ctx context.Context, issueID string) ([]multicaComment, error)
	AddComment(ctx context.Context, issueID, content, idempotencyKey string) error
	SetMetadata(ctx context.Context, issueID, key, value string) error
}

// RealMulticaClient implements MulticaClient by invoking the multica CLI.
type RealMulticaClient struct{}

func NewRealMulticaClient() *RealMulticaClient {
	return &RealMulticaClient{}
}

func runMultica(ctx context.Context, args ...string) error {
	cmd := exec.CommandContext(ctx, "multica", args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("multica %s failed: %w (output: %s)", strings.Join(args[:min(3, len(args))], " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func runMulticaOutput(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "multica", args...)
	out, err := cmd.Output()
	if err != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil, fmt.Errorf("multica %s failed: %w (stderr: %s)", strings.Join(args[:min(3, len(args))], " "), err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return nil, fmt.Errorf("multica %s failed: %w", strings.Join(args[:min(3, len(args))], " "), err)
	}
	return out, nil
}

func parseCreatedMulticaIssue(out []byte) multicaIssue {
	trimmed := strings.TrimSpace(string(out))
	if trimmed == "" {
		return multicaIssue{}
	}
	var issue multicaIssue
	if err := json.Unmarshal([]byte(trimmed), &issue); err == nil && issue.ID != "" {
		return issue
	}
	var wrapped struct {
		Issue multicaIssue `json:"issue"`
	}
	if err := json.Unmarshal([]byte(trimmed), &wrapped); err == nil && wrapped.Issue.ID != "" {
		return wrapped.Issue
	}
	return multicaIssue{}
}

func (c *RealMulticaClient) CreateIssue(ctx context.Context, repoName, prNumber, fullURL string) (multicaIssue, error) {
	title := fmt.Sprintf("%s %s", repoName, prNumber)
	description, err := renderPRReviewPrompt(fullURL)
	if err != nil {
		return multicaIssue{}, fmt.Errorf("render PR review prompt: %w", err)
	}
	out, err := runMulticaOutput(ctx, "issue", "create",
		"--assignee", "Codex",
		"--title", title,
		"--description", description,
		"--output", "json",
	)
	if err != nil {
		return multicaIssue{}, err
	}
	return parseCreatedMulticaIssue(out), nil
}

func (c *RealMulticaClient) SearchIssues(ctx context.Context, query string) ([]multicaIssue, error) {
	out, err := runMulticaOutput(ctx, "issue", "search", query, "--include-closed", "--output", "json", "--limit", "20")
	if err != nil {
		return nil, err
	}
	var resp struct {
		Issues []multicaIssue `json:"issues"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return nil, fmt.Errorf("decode multica search output: %w", err)
	}
	return resp.Issues, nil
}

func (c *RealMulticaClient) GetIssue(ctx context.Context, issueID string) (multicaIssue, error) {
	out, err := runMulticaOutput(ctx, "issue", "get", issueID, "--output", "json")
	if err != nil {
		return multicaIssue{}, err
	}
	var issue multicaIssue
	if err := json.Unmarshal(out, &issue); err != nil {
		return multicaIssue{}, fmt.Errorf("decode multica issue output: %w", err)
	}
	return issue, nil
}

func (c *RealMulticaClient) HasActiveRuns(ctx context.Context, issueID string) (bool, error) {
	out, err := runMulticaOutput(ctx, "issue", "runs", issueID, "--active", "--output", "json")
	if err != nil {
		return false, err
	}
	var runs []struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out, &runs); err != nil {
		return false, fmt.Errorf("decode multica active runs output: %w", err)
	}
	return len(runs) > 0, nil
}

func (c *RealMulticaClient) ListComments(ctx context.Context, issueID string) ([]multicaComment, error) {
	out, err := runMulticaOutput(ctx, "issue", "comment", "list", issueID, "--output", "json")
	if err != nil {
		return nil, err
	}
	var comments []multicaComment
	if err := json.Unmarshal(out, &comments); err != nil {
		return nil, fmt.Errorf("decode multica comments output: %w", err)
	}
	return comments, nil
}

func (c *RealMulticaClient) AddComment(ctx context.Context, issueID, content, idempotencyKey string) error {
	return runMultica(ctx, "issue", "comment", "add", issueID,
		"--content", content,
		"--idempotency-key", idempotencyKey,
	)
}

func (c *RealMulticaClient) SetMetadata(ctx context.Context, issueID, key, value string) error {
	return runMultica(ctx, "issue", "metadata", "set", issueID,
		"--key", key,
		"--type", "string",
		"--value", value,
	)
}

// latestTeamReview returns the newest non-bot formal GitHub review submitted by
// a member of team, keeping the later event when timestamps tie.
func latestTeamReview(events []CommentEvent, team []string) (CommentEvent, bool) {
	var latest CommentEvent
	found := false
	for _, e := range events {
		if e.IsBot || isBotLogin(e.Login) || e.State == "" || !slices.Contains(team, e.Login) {
			continue
		}
		if !found || !e.At.Before(latest.At) {
			latest = e
			found = true
		}
	}
	return latest, found
}

type reReviewTrigger struct {
	Reason           string    // "new-commit", "description-edited", "author-comment", or combinations with "+ci-green"
	Key              string    // dedupe/idempotency key: headSHA, "<headSHA>@<RFC3339>", or with ":ci-green"
	HasNewCommit     bool      // true when headRefOid differs from latest team formal review commit (or new commit after comment)
	LastReviewCommit string    // latest team formal review's commit OID ("" for comment-only baseline)
	ActivityAt       time.Time // non-zero when a non-code author update occurred after last team activity
	CIGreen          bool      // true when upgraded for a CI-green follow-up after a non-green re-review
}

// latestTeamActivityAt returns the newest timestamp across all non-bot reviews
// and comments authored by a member of team.
func latestTeamActivityAt(events []CommentEvent, team []string) time.Time {
	var latest time.Time
	for _, e := range events {
		if e.IsBot || isBotLogin(e.Login) || !slices.Contains(team, e.Login) {
			continue
		}
		if e.At.After(latest) {
			latest = e.At
		}
	}
	return latest
}

// skipMulticaReview reports whether automated Multica ticket creation and
// re-reviews should be skipped for pr.
func skipMulticaReview(pr PullRequestDetail, team []string) bool {
	return slices.Contains(team, pr.Author) || pr.HasLabel(labelManualReview)
}

type contributorPRSlot struct {
	Rank  int // 0-based position among the author's open PRs, oldest first
	Total int // total open PRs by this author across the org
}

func isCappedContributor(pr PullRequestDetail, team []string) bool {
	return pr.Author != "" && !slices.Contains(team, pr.Author) && !pr.AuthorIsBot && !isBotLogin(pr.Author)
}

func computeContributorPRSlots(allPRDetails map[string]PullRequestDetail, team []string) map[string]contributorPRSlot {
	byAuthor := make(map[string][]PullRequestDetail)
	for _, pr := range allPRDetails {
		if !isCappedContributor(pr, team) {
			continue
		}
		byAuthor[pr.Author] = append(byAuthor[pr.Author], pr)
	}

	slots := make(map[string]contributorPRSlot)
	for _, prs := range byAuthor {
		slices.SortFunc(prs, func(a, b PullRequestDetail) int {
			if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
				return c
			}
			return cmp.Compare(a.URL, b.URL)
		})
		for i, pr := range prs {
			slots[pr.URL] = contributorPRSlot{Rank: i, Total: len(prs)}
		}
	}
	return slots
}

func formatPRLimitComment(openCount, limit int) string {
	return fmt.Sprintf(`%s
Thanks for contributing to Kubescape!

You currently have **%d open pull requests** across the `+"`kubescape`"+` organization. To help maintainers review contributions carefully, automated review is queued once a contributor has more than **%d open PRs** at a time (oldest PRs are reviewed first).

This PR will be picked up for review automatically once your open PRs across `+"`kubescape`"+` drop to **%d or fewer**. In the meantime, please wait for review on your existing PRs before opening more—and if you aren't sure whether something is worth fixing, feel free to ask first in an issue or on the `+"`#kubescape-dev`"+` Slack channel.`,
		prLimitCommentMarker, openCount, limit, limit)
}

func latestAuthorActivityAfter(pr PullRequestDetail, since time.Time) (time.Time, string) {
	var activityAt time.Time
	var activityReason string
	if !pr.LastAuthorBodyEditAt.IsZero() && pr.LastAuthorBodyEditAt.After(since) {
		activityAt = pr.LastAuthorBodyEditAt
		activityReason = "description-edited"
	}
	for _, e := range pr.Conversation {
		if e.IsBot || isBotLogin(e.Login) || pr.Author == "" || e.Login != pr.Author || !e.At.After(since) {
			continue
		}
		if activityReason == "" || !e.At.Before(activityAt) {
			activityAt = e.At
			activityReason = "author-comment"
		}
	}
	return activityAt, activityReason
}

// needsReReview reports whether pr has new commits or post-review author
// updates (description edits or comments after a non-approved team review).
// When no formal team review exists yet, it falls back to non-bot team
// comments (which excludes pr-limit comments).
func needsReReview(pr PullRequestDetail, team []string) (reReviewTrigger, bool) {
	if skipMulticaReview(pr, team) || isConflicting(pr) || pr.HeadRefOid == "" {
		return reReviewTrigger{}, false
	}

	var hasNewCommit bool
	var lastReviewCommit string
	var activityAt time.Time
	var activityReason string

	if lastRev, found := latestTeamReview(pr.Conversation, team); found {
		hasNewCommit = lastRev.CommitOID != pr.HeadRefOid
		lastReviewCommit = lastRev.CommitOID
		if lastRev.State != reviewApproved {
			since := lastRev.At
			if teamAt := latestTeamActivityAt(pr.Conversation, team); teamAt.After(since) {
				since = teamAt
			}
			activityAt, activityReason = latestAuthorActivityAfter(pr, since)
		}
	} else {
		teamAt := latestTeamActivityAt(pr.Conversation, team)
		if teamAt.IsZero() {
			return reReviewTrigger{}, false
		}
		hasNewCommit = !pr.LastCommitAt.IsZero() && pr.LastCommitAt.After(teamAt)
		activityAt, activityReason = latestAuthorActivityAfter(pr, teamAt)
	}

	if !hasNewCommit && activityReason == "" {
		return reReviewTrigger{}, false
	}

	reason := activityReason
	switch {
	case hasNewCommit && activityReason == "":
		reason = "new-commit"
	case hasNewCommit && activityReason != "":
		reason = "new-commit+" + activityReason
	}

	key := pr.HeadRefOid
	if !activityAt.IsZero() {
		key = fmt.Sprintf("%s@%s", pr.HeadRefOid, activityAt.UTC().Format(time.RFC3339))
	}

	return reReviewTrigger{
		Reason:           reason,
		Key:              key,
		HasNewCommit:     hasNewCommit,
		LastReviewCommit: lastReviewCommit,
		ActivityAt:       activityAt,
	}, true
}

// upgradeTriggerForCIGreen upgrades trigger to a ":ci-green" follow-up when
// CI transitioned to SUCCESS after a previous re-review ran during non-green
// (PENDING/EXPECTED/NONE) CI and no formal team review was posted on HeadRefOid.
// It also preserves the upgraded key once the ":ci-green" ping has been sent.
func upgradeTriggerForCIGreen(pr PullRequestDetail, stored StoredPRState, trigger reReviewTrigger, team []string) reReviewTrigger {
	if pr.CIState != "SUCCESS" || pr.ReviewDecision == reviewApproved {
		return trigger
	}
	ciGreenKey := trigger.Key + ":ci-green"
	if stored.LastReReviewKey == ciGreenKey {
		trigger.Key = ciGreenKey
		trigger.Reason += "+ci-green"
		trigger.CIGreen = true
		return trigger
	}
	if stored.LastReReviewKey != trigger.Key {
		return trigger
	}
	switch stored.LastReReviewCIState {
	case "PENDING", "EXPECTED", "NONE":
	default:
		return trigger
	}
	if lastRev, found := latestTeamReview(pr.Conversation, team); found && lastRev.CommitOID == pr.HeadRefOid {
		return trigger
	}
	trigger.Key = ciGreenKey
	trigger.Reason += "+ci-green"
	trigger.CIGreen = true
	return trigger
}

// selectMatchingMulticaIssue picks the best non-cancelled ticket whose title
// matches expectedTitle exactly, preferring active/non-done tickets over done
// ones and breaking ties by most recent activity.
func selectMatchingMulticaIssue(issues []multicaIssue, expectedTitle string) (multicaIssue, bool) {
	var best multicaIssue
	found := false
	for _, iss := range issues {
		if iss.Title != expectedTitle || iss.Status == "cancelled" {
			continue
		}
		if !found || isBetterMulticaMatch(iss, best) {
			best = iss
			found = true
		}
	}
	return best, found
}

func isBetterMulticaMatch(candidate, current multicaIssue) bool {
	candDone := candidate.Status == "done"
	currDone := current.Status == "done"
	if candDone != currDone {
		return !candDone
	}
	if cmp := candidate.UpdatedAt.Compare(current.UpdatedAt); cmp != 0 {
		return cmp > 0
	}
	return candidate.CreatedAt.After(current.CreatedAt)
}

func isASCIIHex(b byte) bool {
	return (b >= '0' && b <= '9') || (b >= 'a' && b <= 'f')
}

// agentCommentMentionsSHA reports whether any agent comment mentions headSHA
// (either full SHA or a hex-word-bounded prefix of at least 7 characters).
func agentCommentMentionsSHA(comments []multicaComment, headSHA string) bool {
	headSHA = strings.ToLower(strings.TrimSpace(headSHA))
	if len(headSHA) < 7 {
		return false
	}
	prefix := headSHA[:7]
	for _, c := range comments {
		if c.AuthorType != "agent" {
			continue
		}
		content := strings.ToLower(c.Content)
		searchFrom := 0
		for {
			rel := strings.Index(content[searchFrom:], prefix)
			if rel < 0 {
				break
			}
			idx := searchFrom + rel
			if idx == 0 || !isASCIIHex(content[idx-1]) {
				end := idx + len(prefix)
				for end < len(content) && isASCIIHex(content[end]) {
					end++
				}
				tok := content[idx:end]
				if len(tok) <= len(headSHA) && strings.HasPrefix(headSHA, tok) {
					return true
				}
			}
			searchFrom = idx + len(prefix)
		}
	}
	return false
}

func agentCommentAfter(comments []multicaComment, since time.Time) bool {
	for _, c := range comments {
		if c.AuthorType == "agent" && c.CreatedAt.After(since) {
			return true
		}
	}
	return false
}

func agentAlreadyChecked(comments []multicaComment, headSHA string, trigger reReviewTrigger, minAgentAt time.Time) bool {
	if trigger.CIGreen {
		if minAgentAt.IsZero() {
			return false
		}
		if trigger.HasNewCommit && !agentCommentMentionsSHA(comments, headSHA) {
			return false
		}
		if !trigger.ActivityAt.IsZero() && !agentCommentAfter(comments, trigger.ActivityAt) {
			return false
		}
		return agentCommentAfter(comments, minAgentAt)
	}
	if !trigger.HasNewCommit && trigger.ActivityAt.IsZero() {
		return false
	}
	if trigger.HasNewCommit && !agentCommentMentionsSHA(comments, headSHA) {
		return false
	}
	if !trigger.ActivityAt.IsZero() && !agentCommentAfter(comments, trigger.ActivityAt) {
		return false
	}
	return true
}

func shortSHA(sha string) string {
	return sha[:min(7, len(sha))]
}
