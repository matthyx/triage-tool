# TODO

Evidence-gated follow-ups based on `triage-tool stats --since 7d`.

## Open

- [ ] **Prune old SQLite diagnostics rows (if DB grows)**
  - **Context:** ~648 KB after 5 days / 21 runs (~47 MB/year).
  - **Trigger:** Only needed if running at high frequency long-term; add a 90-day retention prune on `contributor_snapshots`, `pr_events`, and `runs`.

## Resolved

- [x] **Cache `multica_issue_id` at ticket creation time**
  - **Outcome:** Implemented via `multica issue create --output json` and `SaveMulticaTicket` in `syncMulticaTickets`. 5-day stats showed 164/252 (65%) newly created/promoted tickets later got re-reviewed, making this a clear win.

- [x] **Evaluate capping re-reviews on pre-cap backlog PRs**
  - **Outcome:** Dropped after 5-day stats showed only 59/381 (15%) re-reviews occurred while an author was over cap, and almost all targeted their ≤5 active PRs rather than old `#6+` backlog PRs.
