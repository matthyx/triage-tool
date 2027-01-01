# triage-tool

Keeps the `kubescape` GitHub Projects boards in sync with reality: it adds untracked
open issues and pull requests to the bug and PR boards, moves closed or merged items
to **To Archive**, routes open PRs between **Waiting on Author** and **Needs Reviewer**
based on who spoke last in the conversation — plus whether the PR has a
**merge conflict** or an **outstanding change request** — manages the **`needs-rebase`** label
on conflicting and resolved PRs across tracked repositories, empties the **To Archive** column on
both boards by archiving all items there before exit, and prints a priority report of the PRs
needing attention.

Routing only ever touches items whose current status is unset, *Waiting on Author*, or
*Needs Reviewer*, so a manually curated column is never overwritten. If the PR board is
not shaped as expected — a routing option missing, the options split across several
fields, or the status field not named `Status` — routing disables itself for that run
and prints the reason instead of guessing.

## Routing precedence

Every routing decision is made by one function (`routeTargetWithContext`), in this fixed order:

0. **Cap-held PR.** If the PR is held over the org-wide 5-PR cap (has the
   `<!-- triage-tool:pr-limit -->` marker in GitHub or SQLite, author currently has > 5
   open PRs, and no formal `myTeam` review exists), the column is *Waiting on Author*,
   reason `pr-limit-held`.
1. **Last commenter.** Work out the column the conversation implies: *Waiting on Author*
   if someone on the team spoke last, *Needs Reviewer* if the team took part and someone else replied.
   Automated comments (`<!-- triage-tool:pr-limit -->` included) are ignored.
2. **Nothing to do.** If that rule has no opinion — the team never spoke on the PR — the run
   stops here and the PR is left alone. No non-cap signal can override this.
3. **Merge conflict.** Otherwise, if GitHub reports the PR as `CONFLICTING` — or reports
   `UNKNOWN`/`""` while the PR carries the `needs-rebase` label — the column is
   *Waiting on Author*, reason `merge-conflict`.
4. **Outstanding change request.** Otherwise, if a change request is still unaddressed,
   the column is *Waiting on Author*, reason `changes-requested`.
5. **Completed silent re-review.** Otherwise, if the last-commenter verdict is
   *Needs Reviewer*, GitHub still reports `CHANGES_REQUESTED`, Multica confirmed a
   re-review completed for the current trigger (`last_rereview_completed_key`), and CI is
   not `PENDING`/`EXPECTED`, the column is *Waiting on Author*, reason
   `rereviewed-still-blocked`.
6. **Already approved at head.** Otherwise, if the last-commenter verdict is
   *Needs Reviewer* and the PR carries an `APPROVED` decision whose latest formal
   `myTeam` review is `APPROVED` on the current `headRefOid`, the column is
   *Waiting on Author*, reason `approved`.
7. **Fall through.** Otherwise the last-commenter answer stands, reason `last-commenter`.

Conflict outranks an outstanding change request only in the reason that gets logged —
both resolve to the same column. A merge conflict is a machine-verifiable fact while
"unaddressed change request" is a derived judgement, so the more objective reason is the
one printed.

Every override can only route **toward** *Waiting on Author*; none can ever introduce a
*Needs Reviewer* verdict the last-commenter rule did not already produce.

### Merge conflicts and "needs-rebase" label

GitHub computes mergeability asynchronously, so `mergeable` is often `UNKNOWN` on a cold
query — around 30% of PRs in practice, collapsing to near zero on an immediate re-query.
For routing and re-review gating, `needs-rebase` bridges `UNKNOWN`/`""` queries so a
known-conflicting PR stays treated as conflicting until GitHub explicitly reports
`MERGEABLE`.

In addition to routing on the project board, the tool automatically reconciles the
`needs-rebase` label across all open PRs in tracked repositories:
- When a PR is reported as `CONFLICTING` and does not have the `needs-rebase` label, the label is added (and automatically created in the repository if not already present).
- When the conflict is resolved and GitHub reports the PR as `MERGEABLE`, the `needs-rebase` label is removed.
- `UNKNOWN` mergeability leaves the label untouched until GitHub computes the mergeable state.

### When a change request counts as "addressed"

A change request is considered addressed by **either** a commit newer than the review
**or** a comment from the PR author after it. Both halves are approximations, and they
are wrong in **both** directions:

- A rebase or cherry-pick can carry a commit timestamp older than the actual push, so a
  real fix can look unaddressed and the PR stays in *Waiting on Author*.
- The tip commit counts as an author action regardless of who actually pushed it, so a
  commit pushed by the **reviewer** reads as the author's fix. This is live: in
  `kubescape/node-agent#808` the tip commit was pushed by the reviewer, 30 days after the
  change request, and the PR reads as "addressed".

The second case is the reason this is safe to ship on approximations: **when the heuristic
guesses "addressed" wrongly, the tool behaves as it did before this feature
existed** — control falls through to the last-commenter answer, so no PR ends up anywhere
the old rule would not have put it.

The change request itself may come from **any** human reviewer, not just mine. Change
requests from bots are ignored. If GitHub says a change request is outstanding but none is
visible in the fetched conversation window, the PR is pinned conservatively.

## Reading the routing output

| Line | Meaning |
| --- | --- |
| `moved pr <url> from "<a>" to "<b>" (<reason>)` | The board was changed. Reasons: `pr-limit-held`, `merge-conflict`, `changes-requested`, `rereviewed-still-blocked`, `approved`, `last-commenter`. |
| `would move pr <url> from "<a>" to "<b>" (<reason>)` | Same, under `TRIAGE_ROUTING_DRY_RUN`. |
| `added "needs-rebase" label to <url>` | The `needs-rebase` label was added. |
| `would add "needs-rebase" label to <url>` | Same, under `TRIAGE_ROUTING_DRY_RUN`. |
| `removed "needs-rebase" label from <url>` | The `needs-rebase` label was removed. |
| `would remove "needs-rebase" label from <url>` | Same, under `TRIAGE_ROUTING_DRY_RUN`. |
| `commented "check again" on multica issue <id> for pr <url> (...)` | Re-review requested on an existing Multica ticket. |
| `would comment "check again" on multica issue <id> for pr <url> (...)` | Same, under `TRIAGE_REREVIEW_DRY_RUN`. |
| `deferred untracked pulls (draft/conflicting): <n>` | Untracked draft or merge-conflicting PRs held off the PR board until ready. |
| `created multica issue for pr <url>` | Multica review ticket created for a newly tracked PR. |
| `would create multica issue for pr <url>` | Same, under `TRIAGE_MULTICA_DRY_RUN`. |
| `promoted multica issue for pr <url>` | Multica review ticket created for a previously PR-limit-held PR once back within the cap. |
| `would promote multica issue for pr <url>` | Same, under `TRIAGE_MULTICA_DRY_RUN`. |
| `commented pr-limit on <url> (<n> open PRs by <author>, limit 5)` | One-time GitHub comment posted when a contributor exceeds the 5-open-PR cap. |
| `would comment pr-limit on <url> (<n> open PRs by <author>, limit 5)` | Same, under `TRIAGE_MULTICA_DRY_RUN`. |

The `by-conflict` and `by-changes-requested` counters in the routing summary count
**decisions, not mutations**, so they include PRs already sitting in the right column.

## Multica PR reviews

When an untracked PR from outside `myTeam` (without the `manual-review` label) is
evaluated for automated review, the tool first applies pre-Multica gates:

- **Drafts and merge conflicts:** Untracked PRs that are drafts or reported as
  `CONFLICTING` are deferred from being added to the PR board (and do not open a Multica
  ticket) until they leave draft and resolve conflicts. Conflicting PRs still receive the
  `needs-rebase` label and still count toward their author's open PR total.
- **Per-contributor open PR cap (5 org-wide):** For non-team, non-bot contributors (bots
  such as `dependabot[bot]` are exempt), all open PRs across the `kubescape` organization
  **except those labeled `manual-review`** (since they do not consume automated review
  capacity) are ordered oldest-first (by creation time, then URL). Only the oldest 5 open
  PRs are eligible for automated Multica tickets. Newer PRs beyond slot 5 are still tracked
  on the PR board, do not open a Multica ticket, and receive a one-time GitHub comment
  marked with `<!-- triage-tool:pr-limit -->` explaining the cap and linking `#kubescape-dev`.
- **Automatic promotion:** When a previously held PR (marked with
  `<!-- triage-tool:pr-limit -->` in GitHub or durably recorded in SQLite) belongs to an
  author whose open PR count across `kubescape` has dropped to **5 or fewer**, the next run
  searches Multica and creates its review ticket if none exists yet (and no formal `myTeam`
  review has been submitted). For newly added PRs without a prior limit comment, the oldest
  5 open PRs still receive tickets immediately.

For eligible PRs, the tool creates a Multica task assigned to
`Codex`. Its review instructions live in
[`prompts/pr-review.tmpl`](prompts/pr-review.tmpl), a Go text template with a `PRURL`
field. Edit this file to change the review policy, then rebuild with `go build .`.
The template is embedded in the binary, so deployment needs no separate prompt file.
Changes apply to newly created tasks; existing Multica tasks retain their descriptions.

The prompt covers related and rejected PRs, necessity, correctness, regression risk,
validation, maintainability, review history, evidence, approval criteria, a summary,
and safe execution. These are instructions for the reviewing agent; the triage tool
does not itself enforce the review policy or provide an execution sandbox.

### Re-reviews on PR updates

For open, non-conflicting PRs outside `myTeam` (excluding PRs with the `manual-review`
label, cap-held PRs over the 5-PR limit without a formal `myTeam` review, PRs newly
added in the current run, and PRs parked in **To Archive**), the tool checks the PR
against the latest formal GitHub review submitted by a member of `myTeam` — or, when no
formal review exists yet, falls back to the latest non-automated `myTeam` comment
(excluding `pr-limit` comments). A re-review is triggered when either:

- the PR's current `headRefOid` differs from that review's commit OID (new commits pushed, or reviewed commit missing after a force-push); for the comment-only fallback, `LastCommitAt` is newer than the team comment; or
- the latest formal `myTeam` review was not `APPROVED` (or there is only a team comment), and the PR author subsequently edited the PR description or posted a comment/reply after the latest `myTeam` activity.

Additionally, if a prior re-review for the current trigger ran while CI was
`PENDING`, `EXPECTED`, or absent (`NONE`), CI has since turned `SUCCESS`, the PR is not
`APPROVED`, and no formal `myTeam` review exists on `headRefOid`, the trigger upgrades
to `<key>:ci-green` to request one targeted follow-up review.

When triggered, it searches Multica for the matching non-cancelled ticket titled `<repo> <number>` (including `done` tickets, since GitHub is the source of truth) and posts `"check again"` if:

- the ticket is not in `todo` or `backlog` (idle `in_progress` tickets are eligible and guarded by active-run checks);
- the ticket has not already completed the current trigger (`last_rereview_completed_key`);
- the ticket does not already record `triage_last_rereview_sha` for the current trigger key (`<headRefOid>`, `<headRefOid>@<timestamp>`, or with `:ci-green`);
- no Multica agent run is currently active on the ticket; and
- no agent comment on the ticket already covers the trigger (mentions `headRefOid` for new commits, was posted after the author's update for description edits/comments, or was posted after the `:ci-green` ping).

Comments use `--idempotency-key triage-rereview-<key>` and record `triage_last_rereview_sha` in ticket metadata. SQLite records `last_rereview_key` and `last_rereview_ci_state` when sending, and records `last_rereview_completed_key` only after confirming no active run and a matching agent comment. `triggerReReviews` runs before `routeOpenPRs` so newly confirmed completions route immediately on the same run.

## Design decisions & trade-offs

The following choices intentionally trade edge-case precision for keeping **Needs Reviewer** accurate:

1. **`pr-limit` comments ignored + `pr-limit-held` routing override:** `<!-- triage-tool:pr-limit -->` comments are posted using a maintainer token, so treating them as human conversation caused author replies (`"thanks"`) to pull cap-held PRs into *Needs Reviewer*. Marking them automated and routing cap-held PRs directly to *Waiting on Author* is an intentional exception to the P1 last-commenter gate (it still only ever moves items toward *Waiting on Author*).
2. **`needs-rebase` label as conflict cache across `UNKNOWN`:** On cold GraphQL queries, GitHub often reports `mergeable=UNKNOWN`. Treating `needs-rebase` as conflicting whenever `mergeable != MERGEABLE` avoids misrouting known-conflicting PRs (and wasting re-reviews). Trade-off: after a rebase fixes conflicts, the PR may stay treated as conflicting for one extra run until GitHub returns `MERGEABLE` and `syncNeedsRebaseLabels` removes the label.
3. **Prompt change + SQLite-confirmed `last_rereview_completed_key`:** Previously, silent Multica re-reviews (where the agent decided *"request changes remains"* without posting on GitHub) left the author as the last speaker forever. We now both ask the agent to post a concise GitHub reply when blockers remain *and* fall back to `rereviewed-still-blocked` once completion is confirmed in Multica. Confirming via `last_rereview_completed_key` (instead of `last_rereview_key`) avoids a race window where a run moves a PR to *Waiting on Author* while a review is still running or after a failed run.
4. **Idle `in_progress` tickets eligible for re-review:** Tickets left in `in_progress` after manual prompts or failed runs previously skipped re-reviews indefinitely. Filtering only `todo` and `backlog` by status and relying on `HasActiveRuns` unsticks them. Trade-off: a ticket intentionally parked in `in_progress` with no active run can still receive `"check again"` on a new PR update.
5. **Comment-only team activity fallback:** Plain issue comments (e.g. `"rebase pls"`) lack a commit SHA baseline, so the fallback compares `LastCommitAt` and author reply/edit timestamps against the team comment. This shares the existing rebase-timestamp caveat: a rebase whose commit date predates the comment won't trigger unless the author also comments.
6. **Targeted `:ci-green` follow-up:** Re-triggering only when the previous re-review ran during `PENDING`/`EXPECTED`/`NONE` CI (not `FAILURE`/`ERROR` or pre-migration empty `""`) *and* no formal `myTeam` review was posted on `headRefOid` prevents redundant reviews on PRs already rejected for code/proof reasons. Empty `CIState` is stored as `"NONE"` so pre-migration rows never trigger a backfill storm.
7. **`APPROVED` at current head routed to *Waiting on Author*:** Project 5 has no *Ready to Merge* column. Keeping approved PRs whose latest formal team approval matches `headRefOid` out of *Needs Reviewer* prevents `"thanks!"` comments from pulling them back. Trade-off: if an author comments on an approved PR to request a CI rerun or merge, it surfaces in the CLI attention report (`APPROVED & READY TO MERGE`) rather than *Needs Reviewer*.

## Diagnostics & Caching (SQLite)

By default, `triage-tool` persists run history, durable PR state (including `pr-limit`
comment timestamps that survive past GitHub's 30-comment fetch window), contributor
open-PR snapshots, Multica ticket/re-review caches, and TTL-cached GitHub metadata
(project IDs, board options, and repository label IDs) in a pure-Go SQLite database at
`~/.cache/triage-tool/triage.db` (via `os.UserCacheDir()`).

Run `triage-tool stats` to inspect periodic diagnostics offline (no `GITHUB_TOKEN` required):

```bash
triage-tool stats --since 7d
```

Flags:
- `--since` — lookback window (e.g. `24h`, `7d`, `30d`; default `7d`).
- `--db` — override database path (defaults to `TRIAGE_DB_PATH` or `~/.cache/triage-tool/triage.db`).

## Environment variables

| Variable | Purpose |
| --- | --- |
| `GITHUB_TOKEN` | **Required** (except for `stats`). Token for the GraphQL API. Also read from a `.env` file. |
| `TRIAGE_DB_PATH` | Path to the SQLite diagnostics/cache database. Defaults to `$XDG_CACHE_HOME/triage-tool/triage.db`. Set to `off` (or `none`/`false`/`0`) to disable persistence. |
| `TRIAGE_ROUTING_DRY_RUN` | When set to any non-empty value, board routing and label management run in dry-run mode and log intended mutations without writing to GitHub. |
| `TRIAGE_MULTICA_DRY_RUN` | When set to any non-empty value, Multica ticket creation, promotion, and GitHub PR-limit comments run in dry-run mode and log intended actions without writing to Multica or GitHub. |
| `TRIAGE_REREVIEW_DRY_RUN` | When set to any non-empty value, Multica re-review checks run in dry-run mode and log intended `"check again"` comments without writing comments or metadata to Multica. |
| `TRIAGE_CONCURRENCY` | Maximum concurrent workers for API operations (defaults to `min(8, max(1, GOMAXPROCS*2))`). |

`TRIAGE_ROUTING_DRY_RUN` gates **board routing and label mutations**. Adding items to boards,
moving closed items to **To Archive**, and archiving items from **To Archive** still write to
the live boards while it is set.

## Rollback

GitHub Projects V2 has no bulk undo, so recovery from a bad routing run is manual: set
`routableStatuses` to `[]string{}` to disable routing entirely, hand-correct the affected
items on the board, then re-review before re-enabling.

To disable only the **merge-conflict and change-request signals** while leaving
last-commenter routing intact, replace the body of `routeTarget` with a single line:

```go
return classifyReviewStatus(pr.Conversation, team), reasonLastCommenter
```

That is the kill switch for this feature. It restores the previous behaviour exactly,
since the last-commenter rule itself is never modified by the signals.
