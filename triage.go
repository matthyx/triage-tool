package main

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	mapset "github.com/deckarep/golang-set/v2"
	"github.com/gammazero/workerpool"
)

const (
	bugTrackingBoard = "4"
	prTrackingBoard  = "5"
	maxConcurrency   = 8
)

var myTeam = []string{"matthyx", "entlein", "slashben", "jnathangreeg", "shanyl9", "kooomix", "itsmeital", "rotemamsa"}

func workerPoolSize() int {
	if s := os.Getenv("TRIAGE_CONCURRENCY"); s != "" {
		if n, err := strconv.Atoi(s); err == nil && n > 0 {
			return n
		}
	}
	return min(maxConcurrency, max(1, runtime.GOMAXPROCS(0)*2))
}

func Run(ctx context.Context, client GHClient, multica MulticaClient) {
	RunWithStore(ctx, client, multica, noopStore{})
}

func RunWithStore(ctx context.Context, client GHClient, multica MulticaClient, store Store) {
	if store == nil {
		store = noopStore{}
	}
	start := time.Now()
	defer func() {
		fmt.Printf("Total time: %v\n", time.Since(start))
	}()

	runID, err := store.StartRun(ctx, start.UTC())
	if err != nil {
		fmt.Printf("warning: failed to record run start: %v\n", err)
	}

	allIssues, allPulls, allPRDetails, bugItems, prItems := fetchTriageData(ctx, client, 100)
	now := time.Now().UTC()
	storedStates, err := store.SyncOpenPRs(ctx, runID, now, allPRDetails)
	if err != nil {
		fmt.Printf("warning: failed to sync open PRs to store: %v\n", err)
		storedStates = nil
	}
	if storedStates == nil {
		storedStates = make(map[string]StoredPRState)
	}

	issueURLs, prURLs, deferredPulls := findUntrackedItems(allIssues, allPulls, allPRDetails, bugItems, prItems)
	bugProjectID, prProjectID := getProjectIDs(ctx, client)
	newPRItems := addUntrackedItems(ctx, client, bugProjectID, prProjectID, issueURLs, prURLs)
	prItems = append(prItems, newPRItems...)
	multicaRes := syncMulticaTickets(ctx, client, multica, store, runID, storedStates, allPRDetails, prItems, newPRItems)
	for _, u := range multicaRes.CommentedURLs {
		st := storedStates[u]
		if st.PRLimitCommentedAt.IsZero() {
			st.PRLimitCommentedAt = now
		}
		storedStates[u] = st
	}
	movedBugItems, movedPRItems := archiveClosedItems(ctx, client, bugProjectID, prProjectID, bugItems, prItems)
	rereviewSent, rereviewErrors, rereviewCompleted := triggerReReviews(ctx, multica, store, runID, storedStates, allPRDetails, prItems, slices.Concat(prURLs, multicaRes.CreatedURLs))
	for u, completedKey := range rereviewCompleted {
		st := storedStates[u]
		st.LastReReviewCompletedKey = completedKey
		storedStates[u] = st
	}
	routedMoved := routeOpenPRs(ctx, client, prProjectID, prItems, allPRDetails, storedStates)
	labelsChanged := syncNeedsRebaseLabels(ctx, client, allPRDetails)
	archivedPRs := emptyToArchiveColumns(ctx, client, bugProjectID, prProjectID, bugItems, prItems, movedBugItems, movedPRItems, 100)

	snaps := buildContributorSnapshots(runID, time.Now().UTC(), allPRDetails, storedStates, myTeam, maxOpenPRsPerContributor)
	if err := store.RecordContributorSnapshots(ctx, snaps); err != nil {
		fmt.Printf("warning: failed to record contributor snapshots: %v\n", err)
	}

	if runID > 0 {
		rec := RunRecord{
			ID:              runID,
			StartedAt:       start.UTC(),
			DurationMs:      time.Since(start).Milliseconds(),
			OpenIssues:      allIssues.Cardinality(),
			OpenPRs:         allPulls.Cardinality(),
			UntrackedPRs:    len(prURLs),
			DeferredPRs:     deferredPulls,
			MulticaCreated:  multicaRes.Created,
			MulticaPromoted: multicaRes.Promoted,
			MulticaHeld:     multicaRes.Held,
			LimitCommented:  multicaRes.Commented,
			ReReviewSent:    rereviewSent,
			RoutedMoved:     routedMoved,
			LabelsChanged:   labelsChanged,
			ArchivedPRs:     archivedPRs,
			Errors:          multicaRes.Errors + rereviewErrors,
		}
		if err := store.FinishRun(ctx, rec); err != nil {
			fmt.Printf("warning: failed to finish run record: %v\n", err)
		}
	}

	printAttentionReport(allPRDetails)
}

func fetchTriageData(ctx context.Context, client GHClient, limit int) (allIssues, allPulls mapset.Set[string], allPRDetails map[string]PullRequestDetail, bugItems, prItems []ProjectItem) {
	var errI, errP error

	var initWG sync.WaitGroup

	initWG.Go(func() {
		var boardWG sync.WaitGroup
		boardWG.Go(func() {
			bugItems, errI = client.GetProjectItemsWithState(ctx, "kubescape", bugTrackingBoard, limit)
		})
		boardWG.Go(func() {
			prItems, errP = client.GetProjectItemsWithState(ctx, "kubescape", prTrackingBoard, limit)
		})
		boardWG.Wait()
	})

	initWG.Go(func() {
		repositories, err := client.GetRepositories(ctx, "kubescape", limit)
		if err != nil {
			panic(err)
		}

		issueChan := make(chan []string, max(runtime.GOMAXPROCS(0), len(repositories)))
		pullChan := make(chan []PullRequestDetail, max(runtime.GOMAXPROCS(0), len(repositories)))
		wp := workerpool.New(workerPoolSize())

		for _, repo := range repositories {
			wp.Submit(func() {
				issues, pulls, err := client.GetIssuesAndPulls(ctx, repo, limit)
				if err != nil {
					fmt.Println("error processing repo:", repo, err)
					return
				}
				if len(issues) > 0 {
					issueChan <- issues
				}
				if len(pulls) > 0 {
					pullChan <- pulls
				}
			})
		}
		wp.StopWait()
		close(issueChan)
		close(pullChan)

		allIssues = mapset.NewSet[string]()
		allPulls = mapset.NewSet[string]()
		allPRDetails = make(map[string]PullRequestDetail)

		for issues := range issueChan {
			allIssues.Append(issues...)
		}
		for pulls := range pullChan {
			for _, pr := range pulls {
				allPulls.Add(pr.URL)
				allPRDetails[pr.URL] = pr
			}
		}
	})

	initWG.Wait()

	if errI != nil {
		panic(errI)
	}
	if errP != nil {
		panic(errP)
	}

	return
}

func findUntrackedItems(allIssues, allPulls mapset.Set[string], allPRDetails map[string]PullRequestDetail, bugItems, prItems []ProjectItem) (issueURLs, prURLs []string, deferredPulls int) {
	fmt.Println("issues", allIssues.Cardinality())
	fmt.Println("pulls", allPulls.Cardinality())

	trackedIssues := mapset.NewSet[string]()
	for _, item := range bugItems {
		trackedIssues.Add(item.URL)
	}
	trackedPulls := mapset.NewSet[string]()
	for _, item := range prItems {
		trackedPulls.Add(item.URL)
	}

	fmt.Println("tracked issues", trackedIssues.Cardinality())
	fmt.Println("tracked pulls", trackedPulls.Cardinality())

	untrackedIssues := allIssues.Difference(trackedIssues)
	untrackedPulls := allPulls.Difference(trackedPulls)
	fmt.Println("untracked issues", untrackedIssues.Cardinality())
	fmt.Println("untracked pulls", untrackedPulls.Cardinality())

	issueURLs = make([]string, 0, untrackedIssues.Cardinality())
	untrackedIssues.Each(func(url string) bool {
		issueURLs = append(issueURLs, url)
		return false
	})

	prURLs = make([]string, 0, untrackedPulls.Cardinality())
	untrackedPulls.Each(func(url string) bool {
		if pr, ok := allPRDetails[url]; ok && (pr.IsDraft || isConflicting(pr)) {
			deferredPulls++
			return false
		}
		prURLs = append(prURLs, url)
		return false
	})
	if deferredPulls > 0 {
		fmt.Printf("deferred untracked pulls (draft/conflicting): %d\n", deferredPulls)
	}

	return
}

func getProjectIDs(ctx context.Context, client GHClient) (bugProjectID, prProjectID string) {
	var errBug, errPR error
	var wg sync.WaitGroup
	wg.Go(func() {
		bugProjectID, errBug = client.GetProjectID(ctx, "kubescape", bugTrackingBoard)
	})
	wg.Go(func() {
		prProjectID, errPR = client.GetProjectID(ctx, "kubescape", prTrackingBoard)
	})
	wg.Wait()
	if errBug != nil {
		panic(errBug)
	}
	if errPR != nil {
		panic(errPR)
	}

	return
}

func addUntrackedItems(ctx context.Context, client GHClient, bugProjectID, prProjectID string, issueURLs, prURLs []string) []ProjectItem {
	var wg sync.WaitGroup
	var newPRItemsMu sync.Mutex
	var newPRItems []ProjectItem

	wg.Go(func() {
		wp := workerpool.New(workerPoolSize())
		for _, url := range issueURLs {
			wp.Submit(func() {
				contentID, err := client.GetContentID(ctx, url)
				if err != nil {
					fmt.Println("error adding issue", url, err)
					return
				}
				_, err = client.AddProjectItemWithIDs(ctx, bugProjectID, contentID)
				if err != nil {
					fmt.Println("error adding issue", url, err)
				} else {
					fmt.Println("added issue", url)
				}
			})
		}
		wp.StopWait()
	})
	wg.Go(func() {
		wp := workerpool.New(workerPoolSize())
		for _, url := range prURLs {
			wp.Submit(func() {
				contentID, err := client.GetContentID(ctx, url)
				if err != nil {
					fmt.Println("error adding pr", url, err)
					return
				}
				itemID, err := client.AddProjectItemWithIDs(ctx, prProjectID, contentID)
				if err != nil {
					fmt.Println("error adding pr", url, err)
				} else {
					fmt.Println("added pr", url)
					newPRItemsMu.Lock()
					newPRItems = append(newPRItems, ProjectItem{
						ID:         itemID,
						URL:        url,
						Closed:     false,
						InArchive:  false,
						StatusName: "",
					})
					newPRItemsMu.Unlock()
				}
			})
		}
		wp.StopWait()
	})
	wg.Wait()

	return newPRItems
}

type multicaSyncResult struct {
	CreatedURLs   []string
	CommentedURLs []string
	Created       int
	Promoted      int
	Held          int
	Commented     int
	Errors        int
}

func buildContributorSnapshots(runID int64, at time.Time, allPRDetails map[string]PullRequestDetail, storedStates map[string]StoredPRState, team []string, limit int) []ContributorSnapshot {
	if runID == 0 {
		return nil
	}
	slots := computeContributorPRSlots(allPRDetails, team)
	byAuthor := make(map[string]*ContributorSnapshot)
	for url, pr := range allPRDetails {
		if !isCappedContributor(pr, team) {
			continue
		}
		snap, ok := byAuthor[pr.Author]
		if !ok {
			snap = &ContributorSnapshot{RunID: runID, At: at, Author: pr.Author}
			byAuthor[pr.Author] = snap
		}
		snap.OpenPRs++
		if pr.IsDraft {
			snap.DraftPRs++
		}
		if pr.Mergeable == mergeableConflicting {
			snap.ConflictingPRs++
		}
		stored := storedStates[url]
		hasLimit := pr.HasPRLimitComment || !stored.PRLimitCommentedAt.IsZero()
		if slot, capped := slots[url]; capped && (slot.Rank >= limit || (hasLimit && slot.Total > limit)) {
			snap.HeldPRs++
		}
	}

	snaps := make([]ContributorSnapshot, 0, len(byAuthor))
	for _, snap := range byAuthor {
		if snap.OpenPRs >= 2 {
			snaps = append(snaps, *snap)
		}
	}
	slices.SortFunc(snaps, func(a, b ContributorSnapshot) int {
		if c := cmp.Compare(b.OpenPRs, a.OpenPRs); c != 0 {
			return c
		}
		return cmp.Compare(a.Author, b.Author)
	})
	return snaps
}

func syncMulticaTickets(ctx context.Context, client GHClient, multica MulticaClient, store Store, runID int64, storedStates map[string]StoredPRState, allPRDetails map[string]PullRequestDetail, prItems []ProjectItem, newPRItems []ProjectItem) multicaSyncResult {
	if store == nil {
		store = noopStore{}
	}
	dryRun := os.Getenv(multicaDryRunEnv) != ""

	newlyAdded := make(map[string]bool, len(newPRItems))
	for _, item := range newPRItems {
		newlyAdded[item.URL] = true
	}

	inArchive := make(map[string]bool)
	tracked := make(map[string]bool)
	for _, item := range prItems {
		if item.Closed || item.InArchive || item.StatusName == statusToArchive {
			inArchive[item.URL] = true
		} else {
			tracked[item.URL] = true
		}
	}

	slots := computeContributorPRSlots(allPRDetails, myTeam)

	var created, promoted, commentedLimit, alreadyHeld, alreadyTicketed, errs atomic.Int64
	var wouldCreate, wouldPromote, wouldCommentLimit atomic.Int64
	var createdURLsMu, commentedURLsMu sync.Mutex
	var createdURLs, commentedURLs []string

	wp := workerpool.New(workerPoolSize())
	for _, url := range slices.Sorted(maps.Keys(allPRDetails)) {
		pr := allPRDetails[url]
		stored := storedStates[url]
		hasLimitComment := pr.HasPRLimitComment || !stored.PRLimitCommentedAt.IsZero()
		if !newlyAdded[url] && !(tracked[url] && hasLimitComment) {
			continue
		}
		if inArchive[url] || skipMulticaReview(pr, myTeam) || pr.IsDraft || isConflicting(pr) {
			continue
		}
		repoName, prNumber, ok := parsePRRepoAndNumber(url)
		if !ok {
			continue
		}

		slot, capped := slots[url]
		// Option A (Hybrid): newly added PRs without a prior limit comment get slots 0..4;
		// previously held PRs only promote once the author's org-wide total drops to <= 5.
		var overCap bool
		if capped {
			if newlyAdded[url] && !hasLimitComment {
				overCap = slot.Rank >= maxOpenPRsPerContributor
			} else {
				overCap = slot.Total > maxOpenPRsPerContributor
			}
		}

		if overCap {
			if hasLimitComment {
				alreadyHeld.Add(1)
				continue
			}
			if _, hasRev := latestTeamReview(pr.Conversation, myTeam); hasRev {
				continue
			}
			wp.Submit(func() {
				if dryRun {
					fmt.Printf("would comment pr-limit on %s (%d open PRs by %s, limit %d)\n", url, slot.Total, pr.Author, maxOpenPRsPerContributor)
					wouldCommentLimit.Add(1)
					return
				}
				prID := pr.ID
				if prID == "" {
					var err error
					prID, err = client.GetContentID(ctx, pr.URL)
					if err != nil {
						fmt.Printf("error getting content id for pr-limit comment on %s: %v\n", url, err)
						errs.Add(1)
						return
					}
				}
				if err := client.AddCommentToPR(ctx, prID, formatPRLimitComment(slot.Total, maxOpenPRsPerContributor)); err != nil {
					fmt.Printf("error commenting pr-limit on %s: %v\n", url, err)
					errs.Add(1)
					return
				}
				now := time.Now().UTC()
				if err := store.MarkPRLimitCommented(ctx, url, now); err != nil {
					fmt.Printf("warning: failed to record pr-limit comment for %s: %v\n", url, err)
				}
				if err := store.RecordPREvent(ctx, PREvent{
					RunID:       runID,
					At:          now,
					PRURL:       url,
					Author:      pr.Author,
					EventType:   "commented_limit",
					AuthorRank:  slot.Rank,
					AuthorTotal: slot.Total,
				}); err != nil {
					fmt.Printf("warning: failed to record pr-limit event for %s: %v\n", url, err)
				}
				fmt.Printf("commented pr-limit on %s (%d open PRs by %s, limit %d)\n", url, slot.Total, pr.Author, maxOpenPRsPerContributor)
				commentedURLsMu.Lock()
				commentedURLs = append(commentedURLs, url)
				commentedURLsMu.Unlock()
				commentedLimit.Add(1)
			})
			continue
		}

		if newlyAdded[url] {
			wp.Submit(func() {
				if dryRun {
					fmt.Printf("would create multica issue for pr %s\n", url)
					wouldCreate.Add(1)
					return
				}
				iss, err := multica.CreateIssue(ctx, repoName, prNumber, url)
				if err != nil {
					fmt.Printf("error creating multica issue for pr %s: %v\n", url, err)
					errs.Add(1)
					return
				}
				now := time.Now().UTC()
				if iss.ID != "" {
					if err := store.SaveMulticaTicket(ctx, url, iss.ID, iss.Identifier, iss.Status, "", now); err != nil {
						fmt.Printf("warning: failed to cache multica ticket for %s: %v\n", url, err)
					}
				}
				if err := store.RecordPREvent(ctx, PREvent{
					RunID:       runID,
					At:          now,
					PRURL:       url,
					Author:      pr.Author,
					EventType:   "ticket_created",
					AuthorRank:  slot.Rank,
					AuthorTotal: slot.Total,
				}); err != nil {
					fmt.Printf("warning: failed to record ticket_created event for %s: %v\n", url, err)
				}
				fmt.Printf("created multica issue for pr %s\n", url)
				createdURLsMu.Lock()
				createdURLs = append(createdURLs, url)
				createdURLsMu.Unlock()
				created.Add(1)
			})
			continue
		}

		if _, hasRev := latestTeamReview(pr.Conversation, myTeam); hasRev {
			continue
		}
		if stored.MulticaIssueID != "" && stored.MulticaStatus != "" && stored.MulticaStatus != "cancelled" {
			alreadyTicketed.Add(1)
			continue
		}
		wp.Submit(func() {
			expectedTitle := fmt.Sprintf("%s %s", repoName, prNumber)
			issues, err := multica.SearchIssues(ctx, expectedTitle)
			if err != nil {
				fmt.Printf("error searching multica ticket for pr %s: %v\n", url, err)
				errs.Add(1)
				return
			}
			if iss, found := selectMatchingMulticaIssue(issues, expectedTitle); found {
				if !dryRun {
					_ = store.SaveMulticaTicket(ctx, url, iss.ID, iss.Identifier, iss.Status, "", time.Now().UTC())
				}
				alreadyTicketed.Add(1)
				return
			}
			if dryRun {
				fmt.Printf("would promote multica issue for pr %s\n", url)
				wouldPromote.Add(1)
				return
			}
			iss, err := multica.CreateIssue(ctx, repoName, prNumber, url)
			if err != nil {
				fmt.Printf("error promoting multica issue for pr %s: %v\n", url, err)
				errs.Add(1)
				return
			}
			now := time.Now().UTC()
			if iss.ID != "" {
				if err := store.SaveMulticaTicket(ctx, url, iss.ID, iss.Identifier, iss.Status, "", now); err != nil {
					fmt.Printf("warning: failed to cache promoted multica ticket for %s: %v\n", url, err)
				}
			}
			if err := store.RecordPREvent(ctx, PREvent{
				RunID:       runID,
				At:          now,
				PRURL:       url,
				Author:      pr.Author,
				EventType:   "promoted",
				AuthorRank:  slot.Rank,
				AuthorTotal: slot.Total,
			}); err != nil {
				fmt.Printf("warning: failed to record promoted event for %s: %v\n", url, err)
			}
			fmt.Printf("promoted multica issue for pr %s\n", url)
			createdURLsMu.Lock()
			createdURLs = append(createdURLs, url)
			createdURLsMu.Unlock()
			promoted.Add(1)
		})
	}
	wp.StopWait()

	held := alreadyHeld.Load()
	if dryRun {
		held += wouldCommentLimit.Load()
		fmt.Printf("multica: %d would-create, %d would-promote, %d held-limit (%d would-comment, %d already-commented), %d already-ticketed, %d errors\n",
			wouldCreate.Load(), wouldPromote.Load(), held, wouldCommentLimit.Load(), alreadyHeld.Load(), alreadyTicketed.Load(), errs.Load())
	} else {
		held += commentedLimit.Load()
		fmt.Printf("multica: %d created, %d promoted, %d held-limit (%d commented, %d already-commented), %d already-ticketed, %d errors\n",
			created.Load(), promoted.Load(), held, commentedLimit.Load(), alreadyHeld.Load(), alreadyTicketed.Load(), errs.Load())
	}

	return multicaSyncResult{
		CreatedURLs:   createdURLs,
		CommentedURLs: commentedURLs,
		Created:       int(created.Load()),
		Promoted:      int(promoted.Load()),
		Held:          int(held),
		Commented:     int(commentedLimit.Load()),
		Errors:        int(errs.Load()),
	}
}

func archiveClosedItems(ctx context.Context, client GHClient, bugProjectID, prProjectID string, bugItems, prItems []ProjectItem) (movedBugItems, movedPRItems []ProjectItem) {
	var wg sync.WaitGroup
	var errBug, errPR error
	// Archive closed/merged items on both boards
	var bugFieldID, bugOptionID, prFieldID, prOptionID string
	wg.Go(func() {
		bugFieldID, bugOptionID, errBug = client.GetToArchiveFieldOption(ctx, "kubescape", bugTrackingBoard)
	})
	wg.Go(func() {
		prFieldID, prOptionID, errPR = client.GetToArchiveFieldOption(ctx, "kubescape", prTrackingBoard)
	})
	wg.Wait()
	if errBug != nil {
		panic(errBug)
	}
	if errPR != nil {
		panic(errPR)
	}

	var movedBugMu, movedPRMu sync.Mutex
	wg.Go(func() {
		wp := workerpool.New(workerPoolSize())
		for _, item := range bugItems {
			if !item.Closed || item.InArchive {
				continue
			}
			wp.Submit(func() {
				err := client.UpdateProjectItemField(ctx, bugProjectID, item.ID, bugFieldID, bugOptionID)
				if err != nil {
					fmt.Println("error moving issue to archive", item.URL, err)
				} else {
					fmt.Println("moved issue to archive", item.URL)
					movedBugMu.Lock()
					movedBugItems = append(movedBugItems, item)
					movedBugMu.Unlock()
				}
			})
		}
		wp.StopWait()
	})
	wg.Go(func() {
		wp := workerpool.New(workerPoolSize())
		for _, item := range prItems {
			if !item.Closed || item.InArchive {
				continue
			}
			wp.Submit(func() {
				err := client.UpdateProjectItemField(ctx, prProjectID, item.ID, prFieldID, prOptionID)
				if err != nil {
					fmt.Println("error moving pr to archive", item.URL, err)
				} else {
					fmt.Println("moved pr to archive", item.URL)
					movedPRMu.Lock()
					movedPRItems = append(movedPRItems, item)
					movedPRMu.Unlock()
				}
			})
		}
		wp.StopWait()
	})
	wg.Wait()

	return movedBugItems, movedPRItems
}

// emptyToArchiveColumns archives every item sitting in the "To Archive" column on both boards.
func emptyToArchiveColumns(ctx context.Context, client GHClient, bugProjectID, prProjectID string, bugItems, prItems, movedBugItems, movedPRItems []ProjectItem, limit int) int {
	emptyBoard := func(board, projectID, kind string, boardItems, movedItems []ProjectItem) int64 {
		fetched, err := client.GetToArchiveItems(ctx, "kubescape", board, limit)
		if err != nil {
			fmt.Printf("error fetching To Archive items for board %s: %v\n", board, err)
		}

		seen := make(map[string]bool)
		var toArchive []ProjectItem
		addItem := func(item ProjectItem) {
			if item.ID == "" || seen[item.ID] {
				return
			}
			seen[item.ID] = true
			toArchive = append(toArchive, item)
		}

		for _, item := range fetched {
			addItem(item)
		}
		for _, item := range boardItems {
			if item.InArchive {
				addItem(item)
			}
		}
		for _, item := range movedItems {
			addItem(item)
		}

		var archived atomic.Int64
		wp := workerpool.New(workerPoolSize())
		for _, item := range toArchive {
			wp.Submit(func() {
				if err := client.ArchiveProjectItem(ctx, projectID, item.ID); err != nil {
					fmt.Printf("error archiving %s %s %v\n", kind, item.URL, err)
					return
				}
				archived.Add(1)
				fmt.Printf("archived %s %s\n", kind, item.URL)
			})
		}
		wp.StopWait()
		return archived.Load()
	}

	var archivedIssues, archivedPRs int64
	var wg sync.WaitGroup
	wg.Go(func() {
		archivedIssues = emptyBoard(bugTrackingBoard, bugProjectID, "issue", bugItems, movedBugItems)
	})
	wg.Go(func() {
		archivedPRs = emptyBoard(prTrackingBoard, prProjectID, "pr", prItems, movedPRItems)
	})
	wg.Wait()

	fmt.Printf("archived: %d issues, %d prs\n", archivedIssues, archivedPRs)
	return int(archivedPRs)
}

func routeOpenPRs(ctx context.Context, client GHClient, prProjectID string, prItems []ProjectItem, allPRDetails map[string]PullRequestDetail, storedStates map[string]StoredPRState) int {
	// Route open PRs between columns based on cap-held state, conversation, and
	// durable conflict / re-review / approval signals.
	// Disabled loudly rather than guessed at when the board is not shaped as expected.
	dryRun := os.Getenv("TRIAGE_ROUTING_DRY_RUN") != ""
	prOptions, err := client.GetSingleSelectOptions(ctx, "kubescape", prTrackingBoard)

	wa, okWA := prOptions[statusWaitingOnAuthor]
	nr, okNR := prOptions[statusNeedsReviewer]
	ta := prOptions[statusToArchive]

	switch {
	case err != nil:
		fmt.Printf("routing disabled: %v\n", err)
	case !okWA || !okNR:
		fmt.Println(`routing disabled: board is missing "Waiting on Author" and/or "Needs Reviewer"`)
	case wa.FieldID != nr.FieldID || wa.FieldID != ta.FieldID:
		fmt.Println("routing options span multiple fields, disabling routing")
	case wa.FieldName != statusFieldName:
		fmt.Printf("status field is not named %q, disabling routing\n", statusFieldName)
	default:
		slots := computeContributorPRSlots(allPRDetails, myTeam)
		var mu sync.Mutex
		var candidates, moved, alreadyInTarget, noSuchOption, skippedUnmanaged int
		var byPRLimit, byConflict, byChangesRequested, byReReviewed, byApproved int
		loggedMissingOption := map[string]bool{}

		routeWP := workerpool.New(workerPoolSize())
		for _, item := range prItems {
			// prItems is stale in memory after the archive mutations, so closed
			// items are excluded explicitly rather than by block ordering.
			if item.Closed {
				continue
			}
			if !slices.Contains(routableStatuses, item.StatusName) {
				skippedUnmanaged++
				continue
			}
			pr, ok := allPRDetails[item.URL]
			if !ok {
				continue
			}
			stored := storedStates[item.URL]
			slot, capped := slots[item.URL]
			prLimitHeld := isPRHeldByLimit(pr, stored, slot, capped, myTeam)
			var reReviewCompleted bool
			if !prLimitHeld {
				if trigger, ok := needsReReview(pr, myTeam); ok {
					trigger = upgradeTriggerForCIGreen(pr, stored, trigger, myTeam)
					reReviewCompleted = stored.LastReReviewCompletedKey != "" && stored.LastReReviewCompletedKey == trigger.Key
				}
			}
			target, reason := routeTargetWithContext(pr, myTeam, routeContext{
				PRLimitHeld:       prLimitHeld,
				ReReviewCompleted: reReviewCompleted,
			})
			if target == "" {
				continue
			}
			candidates++
			// Counted here, above the disposition guards, so the counters mean
			// "decisions produced by a new signal" - including PRs already in the
			// right column. These increments run on the single-threaded loop
			// goroutine (before routeWP.Submit), so they need no mutex; only
			// moved is touched inside the worker closure under mu.
			switch reason {
			case reasonPRLimitHeld:
				byPRLimit++
			case reasonMergeConflict:
				byConflict++
			case reasonChangesRequested:
				byChangesRequested++
			case reasonReReviewedBlocked:
				byReReviewed++
			case reasonApproved:
				byApproved++
			}
			if item.StatusName == target {
				alreadyInTarget++
				continue
			}
			opt, ok := prOptions[target]
			if !ok {
				noSuchOption++
				if !loggedMissingOption[target] {
					loggedMissingOption[target] = true
					fmt.Printf("no %q option on the PR board\n", target)
				}
				continue
			}
			current := item.StatusName
			if current == "" {
				current = "(none)"
			}
			if dryRun {
				fmt.Printf("would move pr %s from %q to %q (%s)\n", item.URL, current, target, reason)
				continue
			}
			routeWP.Submit(func() {
				err := client.UpdateProjectItemField(ctx, prProjectID, item.ID, opt.FieldID, opt.OptionID)
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					fmt.Printf("error moving pr %s to %q: %v\n", item.URL, target, err)
					return
				}
				moved++
				fmt.Printf("moved pr %s from %q to %q (%s)\n", item.URL, current, target, reason)
			})
		}
		routeWP.StopWait()
		fmt.Printf("routing: %d candidates, %d moved, %d already-in-target, %d no-such-option, %d skipped-unmanaged-status, %d by-conflict, %d by-changes-requested, %d by-pr-limit, %d by-rereviewed, %d by-approved\n",
			candidates, moved, alreadyInTarget, noSuchOption, skippedUnmanaged, byConflict, byChangesRequested, byPRLimit, byReReviewed, byApproved)
		return moved
	}
	return 0
}

func syncNeedsRebaseLabels(ctx context.Context, client GHClient, allPRDetails map[string]PullRequestDetail) int {
	dryRun := os.Getenv("TRIAGE_ROUTING_DRY_RUN") != ""

	urls := slices.Sorted(maps.Keys(allPRDetails))

	var mu sync.Mutex
	repoLabelIDs := make(map[string]string)
	var added, removed, wouldAdd, wouldRemove int

	getLabelID := func(repo string) (string, error) {
		mu.Lock()
		id, ok := repoLabelIDs[repo]
		mu.Unlock()
		if ok {
			return id, nil
		}
		id, err := client.EnsureRepoLabel(ctx, repo, labelNeedsRebase, "ededed", "PR has merge conflicts and needs to be rebased")
		if err != nil {
			return "", err
		}
		mu.Lock()
		repoLabelIDs[repo] = id
		mu.Unlock()
		return id, nil
	}

	wp := workerpool.New(workerPoolSize())
	for _, url := range urls {
		pr := allPRDetails[url]
		hasLabel := pr.HasLabel(labelNeedsRebase)

		switch {
		case pr.Mergeable == mergeableConflicting && !hasLabel:
			if dryRun {
				wouldAdd++
				fmt.Printf("would add %q label to %s\n", labelNeedsRebase, pr.URL)
				continue
			}
			wp.Submit(func() {
				repo := pr.Repository
				if repo == "" {
					if owner, r, ok := parseOwnerAndRepo(pr.URL); ok {
						repo = owner + "/" + r
					}
				}
				labelID, err := getLabelID(repo)
				if err != nil {
					fmt.Printf("error ensuring %q label for %s: %v\n", labelNeedsRebase, repo, err)
					return
				}
				prID := pr.ID
				if prID == "" {
					var err error
					prID, err = client.GetContentID(ctx, pr.URL)
					if err != nil {
						fmt.Printf("error getting content id for %s: %v\n", pr.URL, err)
						return
					}
				}
				if err := client.AddLabelToPR(ctx, prID, labelID); err != nil {
					fmt.Printf("error adding %q label to %s: %v\n", labelNeedsRebase, pr.URL, err)
					return
				}
				mu.Lock()
				added++
				mu.Unlock()
				fmt.Printf("added %q label to %s\n", labelNeedsRebase, pr.URL)
			})

		case pr.Mergeable == mergeableMergeable && hasLabel:
			if dryRun {
				wouldRemove++
				fmt.Printf("would remove %q label from %s\n", labelNeedsRebase, pr.URL)
				continue
			}
			wp.Submit(func() {
				labelID := pr.LabelID(labelNeedsRebase)
				if labelID == "" {
					repo := pr.Repository
					if repo == "" {
						if owner, r, ok := parseOwnerAndRepo(pr.URL); ok {
							repo = owner + "/" + r
						}
					}
					var err error
					labelID, err = getLabelID(repo)
					if err != nil {
						fmt.Printf("error ensuring %q label for %s: %v\n", labelNeedsRebase, repo, err)
						return
					}
				}
				prID := pr.ID
				if prID == "" {
					var err error
					prID, err = client.GetContentID(ctx, pr.URL)
					if err != nil {
						fmt.Printf("error getting content id for %s: %v\n", pr.URL, err)
						return
					}
				}
				if err := client.RemoveLabelFromPR(ctx, prID, labelID); err != nil {
					fmt.Printf("error removing %q label from %s: %v\n", labelNeedsRebase, pr.URL, err)
					return
				}
				mu.Lock()
				removed++
				mu.Unlock()
				fmt.Printf("removed %q label from %s\n", labelNeedsRebase, pr.URL)
			})
		}
	}
	wp.StopWait()

	if dryRun {
		fmt.Printf("labels: %d would-add, %d would-remove\n", wouldAdd, wouldRemove)
		return 0
	}
	fmt.Printf("labels: %d added, %d removed\n", added, removed)
	return added + removed
}

type reReviewOutcome int

const (
	reReviewCommented reReviewOutcome = iota
	reReviewWouldComment
	reReviewAlreadyRequested
	reReviewActiveRun
	reReviewNoTicket
	reReviewSkippedStatus
	reReviewError
	reReviewOutcomeCount
)

func reReviewPR(ctx context.Context, multica MulticaClient, store Store, runID int64, stored StoredPRState, pr PullRequestDetail, trigger reReviewTrigger, repoName, prNumber string, dryRun bool) (reReviewOutcome, string) {
	// Cache fast path #1: already confirmed complete for this exact trigger key.
	if stored.LastReReviewCompletedKey != "" && stored.LastReReviewCompletedKey == trigger.Key {
		return reReviewAlreadyRequested, stored.LastReReviewCompletedKey
	}

	expectedTitle := fmt.Sprintf("%s %s", repoName, prNumber)
	var issue multicaIssue
	var resolvedFromCache bool

	// Cache fast path #2: fetch known Multica issue ID directly, skipping SearchIssues.
	if stored.MulticaIssueID != "" {
		fullIssue, err := multica.GetIssue(ctx, stored.MulticaIssueID)
		if err == nil && fullIssue.ID != "" && fullIssue.Status != "cancelled" && fullIssue.Title == expectedTitle {
			issue = fullIssue
			resolvedFromCache = true
		} else if !dryRun {
			_ = store.ClearMulticaTicket(ctx, pr.URL)
			stored.MulticaIssueID = ""
			stored.LastReReviewKey = ""
			stored.LastReReviewCompletedKey = ""
			stored.LastReReviewCIState = ""
		}
	}

	if !resolvedFromCache {
		issues, err := multica.SearchIssues(ctx, expectedTitle)
		if err != nil {
			fmt.Printf("error searching multica ticket for pr %s: %v\n", pr.URL, err)
			return reReviewError, ""
		}

		var found bool
		issue, found = selectMatchingMulticaIssue(issues, expectedTitle)
		if !found {
			fmt.Printf("no multica ticket found for pr %s (title %s)\n", pr.URL, expectedTitle)
			return reReviewNoTicket, ""
		}

		// Only skip todo and backlog by status; idle in_progress tickets are
		// eligible and guarded by HasActiveRuns below.
		switch issue.Status {
		case "todo", "backlog":
			if !dryRun && stored.MulticaIssueID != issue.ID {
				_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, "", time.Now().UTC())
			}
			return reReviewSkippedStatus, ""
		}

		ticketRef := cmp.Or(issue.Identifier, issue.ID)

		// Search results strip metadata; fetch the full issue so triage_last_rereview_sha works.
		fullIssue, err := multica.GetIssue(ctx, issue.ID)
		if err != nil {
			fmt.Printf("error fetching multica issue %s (%s): %v\n", ticketRef, pr.URL, err)
			return reReviewError, ""
		}
		if fullIssue.ID != "" {
			issue = fullIssue
		}
	}

	ticketRef := cmp.Or(issue.Identifier, issue.ID)
	switch issue.Status {
	case "todo", "backlog":
		if !dryRun && (stored.MulticaIssueID != issue.ID || stored.MulticaStatus != issue.Status) {
			_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, "", time.Now().UTC())
		}
		return reReviewSkippedStatus, ""
	}

	lastMetaKey, _ := issue.Metadata[multicaReReviewMetaKey].(string)
	alreadySent := stored.LastReReviewKey == trigger.Key || lastMetaKey == trigger.Key

	active, err := multica.HasActiveRuns(ctx, issue.ID)
	if err != nil {
		fmt.Printf("error checking active multica runs for %s (%s): %v\n", ticketRef, pr.URL, err)
		return reReviewError, ""
	}
	if active {
		if !dryRun && (stored.MulticaIssueID != issue.ID || stored.MulticaStatus != issue.Status || (alreadySent && stored.LastReReviewKey != trigger.Key)) {
			cacheKey := ""
			if alreadySent {
				cacheKey = trigger.Key
			}
			_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, cacheKey, time.Now().UTC())
		}
		return reReviewActiveRun, ""
	}

	comments, err := multica.ListComments(ctx, issue.ID)
	if err != nil {
		fmt.Printf("error listing multica comments for %s (%s): %v\n", ticketRef, pr.URL, err)
		return reReviewError, ""
	}

	var minAgentAt time.Time
	if trigger.CIGreen && stored.LastReReviewKey == trigger.Key {
		minAgentAt = stored.MulticaSyncedAt
	}
	if alreadySent {
		if agentAlreadyChecked(comments, pr.HeadRefOid, trigger, minAgentAt) {
			if !dryRun {
				now := time.Now().UTC()
				_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, trigger.Key, now)
				_ = store.SaveReReviewOutcome(ctx, pr.URL, trigger.Key, "", now)
			}
			return reReviewAlreadyRequested, trigger.Key
		}
		if !dryRun && (stored.MulticaIssueID != issue.ID || stored.MulticaStatus != issue.Status || stored.LastReReviewKey != trigger.Key) {
			_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, trigger.Key, time.Now().UTC())
		}
		return reReviewAlreadyRequested, ""
	}

	if agentAlreadyChecked(comments, pr.HeadRefOid, trigger, time.Time{}) {
		if !dryRun {
			if err := multica.SetMetadata(ctx, issue.ID, multicaReReviewMetaKey, trigger.Key); err != nil {
				fmt.Printf("warning: failed to backfill multica metadata for %s (%s): %v\n", ticketRef, pr.URL, err)
			}
			now := time.Now().UTC()
			_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, trigger.Key, now)
			backfillCI := ""
			if stored.LastReReviewCIState == "" {
				backfillCI = normalizeCIStateForStore(pr.CIState)
			}
			_ = store.SaveReReviewOutcome(ctx, pr.URL, trigger.Key, backfillCI, now)
		}
		return reReviewAlreadyRequested, trigger.Key
	}

	shortHead := shortSHA(pr.HeadRefOid)
	shortRev := cmp.Or(shortSHA(trigger.LastReviewCommit), "unknown")
	var detail string
	switch {
	case trigger.HasNewCommit && trigger.ActivityAt.IsZero():
		detail = fmt.Sprintf("head %s, last review %s", shortHead, shortRev)
	case !trigger.HasNewCommit && !trigger.ActivityAt.IsZero():
		detail = fmt.Sprintf("%s at %s on head %s", trigger.Reason, trigger.ActivityAt.UTC().Format(time.RFC3339), shortHead)
	default:
		detail = fmt.Sprintf("%s at %s on head %s, last review %s", trigger.Reason, trigger.ActivityAt.UTC().Format(time.RFC3339), shortHead, shortRev)
	}
	if trigger.CIGreen {
		detail += " (ci green)"
	}

	if dryRun {
		fmt.Printf("would comment %q on multica issue %s for pr %s (%s)\n",
			multicaReReviewComment, ticketRef, pr.URL, detail)
		return reReviewWouldComment, ""
	}

	if err := multica.AddComment(ctx, issue.ID, multicaReReviewComment, "triage-rereview-"+trigger.Key); err != nil {
		fmt.Printf("error commenting on multica issue %s for pr %s: %v\n", ticketRef, pr.URL, err)
		return reReviewError, ""
	}
	if err := multica.SetMetadata(ctx, issue.ID, multicaReReviewMetaKey, trigger.Key); err != nil {
		fmt.Printf("warning: failed to set multica metadata for %s (%s): %v\n", ticketRef, pr.URL, err)
	}
	now := time.Now().UTC()
	_ = store.SaveMulticaTicket(ctx, pr.URL, issue.ID, issue.Identifier, issue.Status, trigger.Key, now)
	_ = store.SaveReReviewOutcome(ctx, pr.URL, "", normalizeCIStateForStore(pr.CIState), now)
	_ = store.RecordPREvent(ctx, PREvent{
		RunID:     runID,
		At:        now,
		PRURL:     pr.URL,
		Author:    pr.Author,
		EventType: "rereview_sent",
		Detail:    detail,
	})

	fmt.Printf("commented %q on multica issue %s for pr %s (%s)\n",
		multicaReReviewComment, ticketRef, pr.URL, detail)
	return reReviewCommented, ""
}

func triggerReReviews(ctx context.Context, multica MulticaClient, store Store, runID int64, storedStates map[string]StoredPRState, allPRDetails map[string]PullRequestDetail, prItems []ProjectItem, newlyAddedPRURLs []string) (int, int, map[string]string) {
	if store == nil {
		store = noopStore{}
	}
	dryRun := os.Getenv(multicaReReviewDryRunEnv) != ""

	newlyAdded := make(map[string]bool, len(newlyAddedPRURLs))
	for _, url := range newlyAddedPRURLs {
		newlyAdded[url] = true
	}

	inArchive := make(map[string]bool)
	for _, item := range prItems {
		if item.InArchive || item.StatusName == statusToArchive {
			inArchive[item.URL] = true
		}
	}

	slots := computeContributorPRSlots(allPRDetails, myTeam)
	var candidates int
	var counts [reReviewOutcomeCount]atomic.Int64
	var completedMu sync.Mutex
	completed := make(map[string]string)

	wp := workerpool.New(workerPoolSize())
	for _, url := range slices.Sorted(maps.Keys(allPRDetails)) {
		if newlyAdded[url] || inArchive[url] {
			continue
		}
		pr := allPRDetails[url]
		stored := storedStates[url]
		slot, capped := slots[url]
		if isPRHeldByLimit(pr, stored, slot, capped, myTeam) {
			continue
		}
		trigger, ok := needsReReview(pr, myTeam)
		if !ok {
			continue
		}
		trigger = upgradeTriggerForCIGreen(pr, stored, trigger, myTeam)
		repoName, prNumber, ok := parsePRRepoAndNumber(pr.URL)
		if !ok {
			continue
		}

		candidates++
		wp.Submit(func() {
			outcome, completedKey := reReviewPR(ctx, multica, store, runID, stored, pr, trigger, repoName, prNumber, dryRun)
			counts[outcome].Add(1)
			if completedKey != "" {
				completedMu.Lock()
				completed[url] = completedKey
				completedMu.Unlock()
			}
		})
	}
	wp.StopWait()

	if dryRun {
		fmt.Printf("rereview: %d candidates, %d would-comment, %d already-requested, %d active-run, %d no-ticket, %d skipped-status, %d errors\n",
			candidates, counts[reReviewWouldComment].Load(), counts[reReviewAlreadyRequested].Load(), counts[reReviewActiveRun].Load(), counts[reReviewNoTicket].Load(), counts[reReviewSkippedStatus].Load(), counts[reReviewError].Load())
	} else {
		fmt.Printf("rereview: %d candidates, %d commented, %d already-requested, %d active-run, %d no-ticket, %d skipped-status, %d errors\n",
			candidates, counts[reReviewCommented].Load(), counts[reReviewAlreadyRequested].Load(), counts[reReviewActiveRun].Load(), counts[reReviewNoTicket].Load(), counts[reReviewSkippedStatus].Load(), counts[reReviewError].Load())
	}
	return int(counts[reReviewCommented].Load()), int(counts[reReviewError].Load()), completed
}
