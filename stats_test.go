package main

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestParseSinceDuration(t *testing.T) {
	tests := []struct {
		in      string
		want    time.Duration
		wantErr bool
	}{
		{in: "7d", want: 7 * 24 * time.Hour},
		{in: "1d", want: 24 * time.Hour},
		{in: "24h", want: 24 * time.Hour},
		{in: "90m", want: 90 * time.Minute},
		{in: "", wantErr: true},
		{in: "0d", wantErr: true},
		{in: "-2d", wantErr: true},
		{in: "0h", wantErr: true},
		{in: "nope", wantErr: true},
	}
	for _, tc := range tests {
		got, err := parseSinceDuration(tc.in)
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Errorf("parseSinceDuration(%q) = (%v, %v), want (%v, err=%v)", tc.in, got, err, tc.want, tc.wantErr)
		}
	}
}

func TestFormatRunDuration(t *testing.T) {
	tests := []struct {
		ms   float64
		want string
	}{
		{ms: 420, want: "420ms"},
		{ms: 4500, want: "4.5s"},
		{ms: 78461, want: "1m18s"},
		{ms: 120000, want: "2m00s"},
	}
	for _, tc := range tests {
		if got := formatRunDuration(tc.ms); got != tc.want {
			t.Errorf("formatRunDuration(%v) = %q, want %q", tc.ms, got, tc.want)
		}
	}
}

func TestPrintStatsReport(t *testing.T) {
	var emptyBuf bytes.Buffer
	printStatsReport(&emptyBuf, StatsReport{}, "7d")
	if !strings.Contains(emptyBuf.String(), "No runs recorded") {
		t.Errorf("expected empty message, got:\n%s", emptyBuf.String())
	}

	var buf bytes.Buffer
	t0 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	printStatsReport(&buf, StatsReport{
		RunCount:            4,
		FirstRunAt:          t0,
		LastRunAt:           t0.Add(6 * time.Hour),
		AvgDurationMs:       4500,
		MaxDurationMs:       9000,
		TotalErrors:         1,
		TicketsCreated:      12,
		TicketsPromoted:     3,
		ReReviewsSent:       5,
		LimitComments:       8,
		HeldPRsUnique:       8,
		HeldAuthorsUnique:   2,
		PromotedAfterLimit:  3,
		ClosedAfterLimit:    1,
		StillHeldOpen:       4,
		MedianHoldSeconds:   5400,
		AuthorsDroppedToCap: 1,
		RepeatFlooders: []RepeatFlooderStat{
			{Author: "flooder", FirstWarnedAt: t0, PostWarningPRs: 10, CurrentOpenPRs: 20},
		},
		TopContributors: []ContributorStat{
			{Author: "flooder", OpenPRs: 20, Delta: 5, DraftPRs: 2, ConflictingPRs: 1, HeldPRs: 15},
		},
	}, "7d")

	out := buf.String()
	for _, want := range []string{
		"Triage diagnostics (last 7d)",
		"Count:        4",
		"Avg duration: 4.5s (max 9.0s)",
		"New pr-limit comments: 8 (8 unique PRs, 2 authors)",
		"Tracked held PRs:      3 promoted, 1 closed, 4 still open",
		"Median hold time:      1.5h",
		"Authors dropped <=5:   1 / 2",
		"flooder",
		"+10 PRs",
		"Top Contributors (Latest Run)",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("printStatsReport() missing %q:\n%s", want, out)
		}
	}
}
