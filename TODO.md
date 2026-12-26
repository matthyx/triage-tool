# TODO

Evidence-gated follow-ups to revisit after collecting a week of runs via `triage-tool stats --since 7d`.

- [ ] **Cap re-reviews on pre-cap backlog PRs**
  - **Context:** `syncMulticaTickets` gates *new* tickets and promotions at 5 open PRs per non-team, non-bot contributor, but `triggerReReviews` still fires on any already-ticketed PR (including pre-cap PRs beyond slot 5).
  - **Trigger:** If `pr_events` shows heavy over-cap authors burning Codex runs on old `#6+` PRs, restrict `triggerReReviews` to `slot.Rank < maxOpenPRsPerContributor` (keeping oldest 5 eligible to avoid deadlock).
  - **Check query:**
    ```sql
    SELECT author, COUNT(*) AS rereviews
    FROM pr_events
    WHERE event_type = 'rereview_sent' AND at >= datetime('now', '-7 days')
    GROUP BY author
    ORDER BY rereviews DESC;
    ```

- [ ] **Cache `multica_issue_id` at ticket creation time**
  - **Context:** `RealMulticaClient.CreateIssue` currently discards stdout, so a PR's first re-review still runs one `multica issue search` before caching the ticket ID.
  - **Change:** Pass `--output json` to `multica issue create` and persist the returned `id`, `identifier`, and `status` into `pr_state` via `SaveMulticaTicket` (after verifying the CLI's JSON output shape).

- [ ] **Prune old SQLite diagnostics rows (if DB grows)**
  - **Context:** At ~192 KB after 2 runs, growth is minimal (~42 snapshot rows/run).
  - **Trigger:** Only needed if running at high frequency long-term; add a 90-day retention prune on `contributor_snapshots`, `pr_events`, and `runs`.
