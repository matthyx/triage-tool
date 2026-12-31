package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"math"
	"strconv"
	"strings"
	"time"
)

func parseSinceDuration(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration")
	}
	if daysStr, ok := strings.CutSuffix(s, "d"); ok {
		days, err := strconv.Atoi(daysStr)
		if err != nil || days <= 0 {
			return 0, fmt.Errorf("invalid day duration %q", s)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return d, nil
}

func formatRunDuration(ms float64) string {
	if ms < 1000 {
		return fmt.Sprintf("%dms", int(ms))
	}
	if ms < 60_000 {
		return fmt.Sprintf("%.1fs", ms/1000)
	}
	totalSec := int(math.Round(ms / 1000))
	return fmt.Sprintf("%dm%02ds", totalSec/60, totalSec%60)
}

func formatHoldDuration(seconds float64) string {
	d := time.Duration(seconds * float64(time.Second))
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	hours := d.Hours()
	if hours < 24 {
		return fmt.Sprintf("%.1fh", hours)
	}
	return fmt.Sprintf("%.1fd", hours/24)
}

func printStatsReport(w io.Writer, r StatsReport, sinceLabel string) {
	fmt.Fprintf(w, "Triage diagnostics (last %s)\n", sinceLabel)
	fmt.Fprintf(w, "================================\n")

	if r.RunCount == 0 {
		fmt.Fprintf(w, "No runs recorded in this window.\n")
		return
	}

	fmt.Fprintf(w, "\nRuns\n")
	fmt.Fprintf(w, "  Count:        %d (%s -> %s)\n", r.RunCount, r.FirstRunAt.Format("2006-01-02 15:04"), r.LastRunAt.Format("2006-01-02 15:04"))
	fmt.Fprintf(w, "  Avg duration: %s (max %s)\n", formatRunDuration(r.AvgDurationMs), formatRunDuration(float64(r.MaxDurationMs)))
	fmt.Fprintf(w, "  Total errors: %d\n", r.TotalErrors)

	fmt.Fprintf(w, "\nMultica & %d-PR Cap\n", maxOpenPRsPerContributor)
	fmt.Fprintf(w, "  Tickets created:       %d\n", r.TicketsCreated)
	fmt.Fprintf(w, "  Tickets promoted:      %d\n", r.TicketsPromoted)
	fmt.Fprintf(w, "  Re-reviews sent:       %d\n", r.ReReviewsSent)
	fmt.Fprintf(w, "  New pr-limit comments: %d (%d unique PRs, %d authors)\n", r.LimitComments, r.HeldPRsUnique, r.HeldAuthorsUnique)
	fmt.Fprintf(w, "  Tracked held PRs:      %d promoted, %d closed, %d still open\n", r.PromotedAfterLimit, r.ClosedAfterLimit, r.StillHeldOpen)
	if r.PromotedAfterLimit > 0 || r.ClosedAfterLimit > 0 {
		fmt.Fprintf(w, "  Median hold time:      %s\n", formatHoldDuration(r.MedianHoldSeconds))
	}
	fmt.Fprintf(w, "  Authors dropped <=%d:   %d / %d\n", maxOpenPRsPerContributor, r.AuthorsDroppedToCap, r.HeldAuthorsUnique)

	if len(r.RepeatFlooders) > 0 {
		fmt.Fprintf(w, "\nOpened PRs While Over Cap (After Warning)\n")
		for _, f := range r.RepeatFlooders {
			fmt.Fprintf(w, "  %-22s +%d PRs after %s (now %d open)\n",
				f.Author, f.PostWarningPRs, f.FirstWarnedAt.Format("2006-01-02 15:04"), f.CurrentOpenPRs)
		}
	}

	if len(r.TopContributors) > 0 {
		fmt.Fprintf(w, "\nTop Contributors (Latest Run)\n")
		fmt.Fprintf(w, "  %-22s %5s %6s %6s %9s %5s\n", "AUTHOR", "OPEN", "DELTA", "DRAFT", "CONFLICT", "HELD")
		for _, c := range r.TopContributors {
			delta := fmt.Sprintf("%+d", c.Delta)
			if c.Delta == 0 {
				delta = "0"
			}
			fmt.Fprintf(w, "  %-22s %5d %6s %6d %9d %5d\n",
				c.Author, c.OpenPRs, delta, c.DraftPRs, c.ConflictingPRs, c.HeldPRs)
		}
	}
}

func runStatsCommand(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("stats", flag.ContinueOnError)
	fs.SetOutput(stdout)
	sinceStr := fs.String("since", "7d", "lookback window (e.g. 24h, 7d, 30d)")
	dbFlag := fs.String("db", "", "path to SQLite database (defaults to TRIAGE_DB_PATH or cache dir)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	sinceDur, err := parseSinceDuration(*sinceStr)
	if err != nil {
		return err
	}

	dbPath, disabled, _ := resolveStorePath(*dbFlag)
	if disabled {
		return fmt.Errorf("persistence is disabled via %s", triageDBPathEnv)
	}

	store, err := OpenStore(dbPath)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()

	report, err := store.QueryStats(ctx, time.Now().UTC().Add(-sinceDur))
	if err != nil {
		return err
	}
	printStatsReport(stdout, report, *sinceStr)
	return nil
}
