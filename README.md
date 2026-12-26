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

Every routing decision is made by one function, in this fixed order:

1. **Last commenter.** Work out the column the conversation implies: *Waiting on Author*
   if someone on the team spoke last, *Needs Reviewer* if the team took part and someone else replied.
2. **Nothing to do.** If that rule has no opinion — the team never spoke on the PR — the run
   stops here and the PR is left alone. No other signal can override this.
3. **Merge conflict.** Otherwise, if GitHub reports the PR as `CONFLICTING`, the column
   is *Waiting on Author*, reason `merge-conflict`.
4. **Outstanding change request.** Otherwise, if a change request is still unaddressed,
   the column is *Waiting on Author*, reason `changes-requested`.
5. **Fall through.** Otherwise the last-commenter answer stands, reason `last-commenter`.

Conflict outranks an outstanding change request only in the reason that gets logged —
both resolve to the same column. A merge conflict is a machine-verifiable fact while
"unaddressed change request" is a derived judgement, so the more objective reason is the
one printed.

Step 2 is what makes routing predictable: these signals can only **hold** a PR
in *Waiting on Author*; they never move a PR the last-commenter rule would have left
alone, and they never produce a *Needs Reviewer* the last-commenter rule did not already
produce.

### Merge conflicts and "needs-rebase" label

GitHub computes mergeability asynchronously, so `mergeable` is often `UNKNOWN` on a cold
query — around 30% of PRs in practice, collapsing to near zero on an immediate re-query.
`UNKNOWN` is treated as *no signal*, never as "not conflicting". A conflicted PR may
therefore keep its old column for a run or two; the next run picks it up.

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
| `moved pr <url> from "<a>" to "<b>" (<reason>)` | The board was changed. |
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
  are ordered oldest-first (by creation time, then URL). Only the oldest 5 open PRs are
  eligible for automated Multica tickets. Newer PRs beyond slot 5 are still tracked on the
  PR board, do not open a Multica ticket, and receive a one-time GitHub comment marked
  with `<!-- triage-tool:pr-limit -->` explaining the cap and linking `#kubescape-dev`.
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
label, PRs newly added in the current run, and PRs parked in **To Archive**), the tool
checks the PR against the latest formal GitHub review submitted by a member of `myTeam`.
A re-review is triggered when either:

- the PR's current `headRefOid` differs from that review's commit OID (new commits pushed, or reviewed commit missing after a force-push); or
- the latest formal `myTeam` review was not `APPROVED`, and the PR author subsequently edited the PR description or posted a comment/reply after the latest `myTeam` activity.

When triggered, it searches Multica for the matching non-cancelled ticket titled `<repo> <number>` (including `done` tickets, since GitHub is the source of truth) and posts `"check again"` if:

- the ticket is not in `todo`, `in_progress`, or `backlog`;
- the ticket does not already record `triage_last_rereview_sha` for the current trigger key (`<headRefOid>` for new commits, or `<headRefOid>@<timestamp>` for description edits / author comments);
- no Multica agent run is currently active on the ticket; and
- no agent comment on the ticket already covers the trigger (mentions `headRefOid` for new commits, or was posted after the author's update for description edits / comments).

Comments use `--idempotency-key triage-rereview-<key>` and record `triage_last_rereview_sha` in ticket metadata so repeated runs do not re-trigger for the same update.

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
