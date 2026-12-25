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
	start := time.Now()
	defer func() {
		fmt.Printf("Total time: %v\n", time.Since(start))
	}()

	allIssues, allPulls, allPRDetails, bugItems, prItems := fetchTriageData(ctx, client, 100)
	issueURLs, prURLs := findUntrackedItems(allIssues, allPulls, allPRDetails, bugItems, prItems)
	bugProjectID, prProjectID := getProjectIDs(ctx, client)
	newPRItems := addUntrackedItems(ctx, client, bugProjectID, prProjectID, issueURLs, prURLs)
	prItems = append(prItems, newPRItems...)
	createdPRURLs := syncMulticaTickets(ctx, client, multica, allPRDetails, prItems, newPRItems)
	movedBugItems, movedPRItems := archiveClosedItems(ctx, client, bugProjectID, prProjectID, bugItems, prItems)
	routeOpenPRs(ctx, client, prProjectID, prItems, allPRDetails)
	syncNeedsRebaseLabels(ctx, client, allPRDetails)
	triggerReReviews(ctx, multica, allPRDetails, prItems, slices.Concat(prURLs, createdPRURLs))
	emptyToArchiveColumns(ctx, client, bugProjectID, prProjectID, bugItems, prItems, movedBugItems, movedPRItems, 100)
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

func findUntrackedItems(allIssues, allPulls mapset.Set[string], allPRDetails map[string]PullRequestDetail, bugItems, prItems []ProjectItem) (issueURLs, prURLs []string) {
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

	var deferredPulls int
	prURLs = make([]string, 0, untrackedPulls.Cardinality())
	untrackedPulls.Each(func(url string) bool {
		if pr, ok := allPRDetails[url]; ok && (pr.IsDraft || pr.Mergeable == mergeableConflicting) {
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

func syncMulticaTickets(ctx context.Context, client GHClient, multica MulticaClient, allPRDetails map[string]PullRequestDetail, prItems []ProjectItem, newPRItems []ProjectItem) []string {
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
	var createdURLsMu sync.Mutex
	var createdURLs []string

	wp := workerpool.New(workerPoolSize())
	for _, url := range slices.Sorted(maps.Keys(allPRDetails)) {
		pr := allPRDetails[url]
		if !newlyAdded[url] && !(tracked[url] && pr.HasPRLimitComment) {
			continue
		}
		if inArchive[url] || skipMulticaReview(pr, myTeam) || pr.IsDraft || pr.Mergeable == mergeableConflicting {
			continue
		}
		repoName, prNumber, ok := parsePRRepoAndNumber(url)
		if !ok {
			continue
		}

		slot, capped := slots[url]
		overCap := capped && slot.Rank >= maxOpenPRsPerContributor

		if overCap {
			if pr.HasPRLimitComment {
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
				fmt.Printf("commented pr-limit on %s (%d open PRs by %s, limit %d)\n", url, slot.Total, pr.Author, maxOpenPRsPerContributor)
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
				if err := multica.CreateIssue(ctx, repoName, prNumber, url); err != nil {
					fmt.Printf("error creating multica issue for pr %s: %v\n", url, err)
					errs.Add(1)
					return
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
		wp.Submit(func() {
			expectedTitle := fmt.Sprintf("%s %s", repoName, prNumber)
			issues, err := multica.SearchIssues(ctx, expectedTitle)
			if err != nil {
				fmt.Printf("error searching multica ticket for pr %s: %v\n", url, err)
				errs.Add(1)
				return
			}
			if _, found := selectMatchingMulticaIssue(issues, expectedTitle); found {
				alreadyTicketed.Add(1)
				return
			}
			if dryRun {
				fmt.Printf("would promote multica issue for pr %s\n", url)
				wouldPromote.Add(1)
				return
			}
			if err := multica.CreateIssue(ctx, repoName, prNumber, url); err != nil {
				fmt.Printf("error promoting multica issue for pr %s: %v\n", url, err)
				errs.Add(1)
				return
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

	return createdURLs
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
func emptyToArchiveColumns(ctx context.Context, client GHClient, bugProjectID, prProjectID string, bugItems, prItems, movedBugItems, movedPRItems []ProjectItem, limit int) {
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
}

func routeOpenPRs(ctx context.Context, client GHClient, prProjectID string, prItems []ProjectItem, allPRDetails map[string]PullRequestDetail) {
	// Route open PRs between columns based on who spoke last in the conversation.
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
		var mu sync.Mutex
		var candidates, moved, alreadyInTarget, noSuchOption, skippedUnmanaged int
		var byConflict, byChangesRequested int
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
			target, reason := routeTarget(pr, myTeam)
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
			case reasonMergeConflict:
				byConflict++
			case reasonChangesRequested:
				byChangesRequested++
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
		fmt.Printf("routing: %d candidates, %d moved, %d already-in-target, %d no-such-option, %d skipped-unmanaged-status, %d by-conflict, %d by-changes-requested\n",
			candidates, moved, alreadyInTarget, noSuchOption, skippedUnmanaged, byConflict, byChangesRequested)
	}

}

func syncNeedsRebaseLabels(ctx context.Context, client GHClient, allPRDetails map[string]PullRequestDetail) {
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
	} else {
		fmt.Printf("labels: %d added, %d removed\n", added, removed)
	}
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

func reReviewPR(ctx context.Context, multica MulticaClient, pr PullRequestDetail, trigger reReviewTrigger, repoName, prNumber string, dryRun bool) reReviewOutcome {
	expectedTitle := fmt.Sprintf("%s %s", repoName, prNumber)
	issues, err := multica.SearchIssues(ctx, expectedTitle)
	if err != nil {
		fmt.Printf("error searching multica ticket for pr %s: %v\n", pr.URL, err)
		return reReviewError
	}

	issue, found := selectMatchingMulticaIssue(issues, expectedTitle)
	if !found {
		fmt.Printf("no multica ticket found for pr %s (title %s)\n", pr.URL, expectedTitle)
		return reReviewNoTicket
	}

	switch issue.Status {
	case "todo", "in_progress", "backlog":
		return reReviewSkippedStatus
	}

	ticketRef := cmp.Or(issue.Identifier, issue.ID)

	// Search results strip metadata; fetch the full issue so triage_last_rereview_sha works.
	fullIssue, err := multica.GetIssue(ctx, issue.ID)
	if err != nil {
		fmt.Printf("error fetching multica issue %s (%s): %v\n", ticketRef, pr.URL, err)
		return reReviewError
	}
	if fullIssue.ID != "" {
		issue = fullIssue
		ticketRef = cmp.Or(issue.Identifier, issue.ID)
		switch issue.Status {
		case "todo", "in_progress", "backlog":
			return reReviewSkippedStatus
		}
	}

	if lastKey, ok := issue.Metadata[multicaReReviewMetaKey].(string); ok && lastKey == trigger.Key {
		return reReviewAlreadyRequested
	}

	active, err := multica.HasActiveRuns(ctx, issue.ID)
	if err != nil {
		fmt.Printf("error checking active multica runs for %s (%s): %v\n", ticketRef, pr.URL, err)
		return reReviewError
	}
	if active {
		return reReviewActiveRun
	}

	comments, err := multica.ListComments(ctx, issue.ID)
	if err != nil {
		fmt.Printf("error listing multica comments for %s (%s): %v\n", ticketRef, pr.URL, err)
		return reReviewError
	}
	if agentAlreadyChecked(comments, pr.HeadRefOid, trigger) {
		if !dryRun {
			if err := multica.SetMetadata(ctx, issue.ID, multicaReReviewMetaKey, trigger.Key); err != nil {
				fmt.Printf("warning: failed to backfill multica metadata for %s (%s): %v\n", ticketRef, pr.URL, err)
			}
		}
		return reReviewAlreadyRequested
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

	if dryRun {
		fmt.Printf("would comment %q on multica issue %s for pr %s (%s)\n",
			multicaReReviewComment, ticketRef, pr.URL, detail)
		return reReviewWouldComment
	}

	if err := multica.AddComment(ctx, issue.ID, multicaReReviewComment, "triage-rereview-"+trigger.Key); err != nil {
		fmt.Printf("error commenting on multica issue %s for pr %s: %v\n", ticketRef, pr.URL, err)
		return reReviewError
	}
	if err := multica.SetMetadata(ctx, issue.ID, multicaReReviewMetaKey, trigger.Key); err != nil {
		fmt.Printf("warning: failed to set multica metadata for %s (%s): %v\n", ticketRef, pr.URL, err)
	}

	fmt.Printf("commented %q on multica issue %s for pr %s (%s)\n",
		multicaReReviewComment, ticketRef, pr.URL, detail)
	return reReviewCommented
}

func triggerReReviews(ctx context.Context, multica MulticaClient, allPRDetails map[string]PullRequestDetail, prItems []ProjectItem, newlyAddedPRURLs []string) {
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

	var candidates int
	var counts [reReviewOutcomeCount]atomic.Int64

	wp := workerpool.New(workerPoolSize())
	for _, url := range slices.Sorted(maps.Keys(allPRDetails)) {
		if newlyAdded[url] || inArchive[url] {
			continue
		}
		pr := allPRDetails[url]
		trigger, ok := needsReReview(pr, myTeam)
		if !ok {
			continue
		}
		repoName, prNumber, ok := parsePRRepoAndNumber(pr.URL)
		if !ok {
			continue
		}

		candidates++
		wp.Submit(func() {
			counts[reReviewPR(ctx, multica, pr, trigger, repoName, prNumber, dryRun)].Add(1)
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
}
