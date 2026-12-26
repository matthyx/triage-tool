package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	ghProjectIDCacheTTL    = 24 * time.Hour
	ghBoardOptionsCacheTTL = 24 * time.Hour
	ghRepoLabelCacheTTL    = 7 * 24 * time.Hour
)

type cachedToArchiveOption struct {
	FieldID  string `json:"field_id"`
	OptionID string `json:"option_id"`
}

// CachedGHClient caches slow-changing GitHub metadata (project IDs, board
// options, and repository label IDs) in Store and invalidates exact entries
// when downstream mutations fail.
type CachedGHClient struct {
	inner GHClient
	store Store
	now   func() time.Time

	mu          sync.Mutex
	projectKeys map[string][]string // projectID -> cache keys to invalidate on error
	labelKeys   map[string]string   // labelID -> cache key to invalidate on error
}

func NewCachedGHClient(inner GHClient, store Store) *CachedGHClient {
	if store == nil {
		store = noopStore{}
	}
	return &CachedGHClient{
		inner:       inner,
		store:       store,
		now:         time.Now,
		projectKeys: make(map[string][]string),
		labelKeys:   make(map[string]string),
	}
}

func projectIDCacheKey(owner, board string) string {
	return fmt.Sprintf("project_id:%s:%s", owner, board)
}

func boardOptionsCacheKey(owner, board string) string {
	return fmt.Sprintf("board_options:%s:%s", owner, board)
}

func toArchiveOptionCacheKey(owner, board string) string {
	return fmt.Sprintf("to_archive_option:%s:%s", owner, board)
}

func repoLabelCacheKey(repo, name string) string {
	return fmt.Sprintf("repo_label:%s:%s", repo, name)
}

func (c *CachedGHClient) trackProjectKey(projectID, key string) {
	if projectID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Contains(c.projectKeys[projectID], key) {
		c.projectKeys[projectID] = append(c.projectKeys[projectID], key)
	}
}

func (c *CachedGHClient) trackLabelKey(labelID, key string) {
	if labelID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.labelKeys[labelID] = key
}

func (c *CachedGHClient) invalidateProject(ctx context.Context, projectID string) {
	c.mu.Lock()
	keys := slices.Clone(c.projectKeys[projectID])
	delete(c.projectKeys, projectID)
	c.mu.Unlock()

	for _, key := range keys {
		_ = c.store.DeleteCache(ctx, key)
	}
}

func (c *CachedGHClient) invalidateLabel(ctx context.Context, labelID string) {
	c.mu.Lock()
	key, ok := c.labelKeys[labelID]
	delete(c.labelKeys, labelID)
	c.mu.Unlock()

	if ok {
		_ = c.store.DeleteCache(ctx, key)
	}
}

func (c *CachedGHClient) GetProjectID(ctx context.Context, owner, board string) (string, error) {
	key := projectIDCacheKey(owner, board)
	if raw, ok, err := c.store.GetCache(ctx, key, ghProjectIDCacheTTL); err == nil && ok {
		var id string
		if err := json.Unmarshal(raw, &id); err == nil && id != "" {
			c.trackProjectKey(id, key)
			c.trackProjectKey(id, boardOptionsCacheKey(owner, board))
			c.trackProjectKey(id, toArchiveOptionCacheKey(owner, board))
			return id, nil
		}
	}

	id, err := c.inner.GetProjectID(ctx, owner, board)
	if err != nil {
		return "", err
	}
	if raw, err := json.Marshal(id); err == nil {
		_ = c.store.SetCache(ctx, key, raw, c.now().UTC())
	}
	c.trackProjectKey(id, key)
	c.trackProjectKey(id, boardOptionsCacheKey(owner, board))
	c.trackProjectKey(id, toArchiveOptionCacheKey(owner, board))
	return id, nil
}

func (c *CachedGHClient) GetSingleSelectOptions(ctx context.Context, owner, board string) (map[string]FieldOption, error) {
	key := boardOptionsCacheKey(owner, board)
	if raw, ok, err := c.store.GetCache(ctx, key, ghBoardOptionsCacheTTL); err == nil && ok {
		var opts map[string]FieldOption
		if err := json.Unmarshal(raw, &opts); err == nil && len(opts) > 0 {
			return opts, nil
		}
	}

	opts, err := c.inner.GetSingleSelectOptions(ctx, owner, board)
	if err != nil {
		return nil, err
	}
	if raw, err := json.Marshal(opts); err == nil {
		_ = c.store.SetCache(ctx, key, raw, c.now().UTC())
	}
	return opts, nil
}

func (c *CachedGHClient) GetToArchiveFieldOption(ctx context.Context, owner, board string) (string, string, error) {
	key := toArchiveOptionCacheKey(owner, board)
	if raw, ok, err := c.store.GetCache(ctx, key, ghBoardOptionsCacheTTL); err == nil && ok {
		var cached cachedToArchiveOption
		if err := json.Unmarshal(raw, &cached); err == nil && cached.FieldID != "" && cached.OptionID != "" {
			return cached.FieldID, cached.OptionID, nil
		}
	}

	fieldID, optionID, err := c.inner.GetToArchiveFieldOption(ctx, owner, board)
	if err != nil {
		return "", "", err
	}
	if raw, err := json.Marshal(cachedToArchiveOption{FieldID: fieldID, OptionID: optionID}); err == nil {
		_ = c.store.SetCache(ctx, key, raw, c.now().UTC())
	}
	return fieldID, optionID, nil
}

func (c *CachedGHClient) EnsureRepoLabel(ctx context.Context, repo, name, color, description string) (string, error) {
	key := repoLabelCacheKey(repo, name)
	if raw, ok, err := c.store.GetCache(ctx, key, ghRepoLabelCacheTTL); err == nil && ok {
		var id string
		if err := json.Unmarshal(raw, &id); err == nil && id != "" {
			c.trackLabelKey(id, key)
			return id, nil
		}
	}

	id, err := c.inner.EnsureRepoLabel(ctx, repo, name, color, description)
	if err != nil {
		return "", err
	}
	if raw, err := json.Marshal(id); err == nil {
		_ = c.store.SetCache(ctx, key, raw, c.now().UTC())
	}
	c.trackLabelKey(id, key)
	return id, nil
}

func (c *CachedGHClient) AddProjectItemWithIDs(ctx context.Context, projectID, contentID string) (string, error) {
	id, err := c.inner.AddProjectItemWithIDs(ctx, projectID, contentID)
	if err != nil {
		c.invalidateProject(ctx, projectID)
	}
	return id, err
}

func (c *CachedGHClient) UpdateProjectItemField(ctx context.Context, projectID, itemID, fieldID, optionID string) error {
	err := c.inner.UpdateProjectItemField(ctx, projectID, itemID, fieldID, optionID)
	if err != nil {
		c.invalidateProject(ctx, projectID)
	}
	return err
}

func (c *CachedGHClient) ArchiveProjectItem(ctx context.Context, projectID, itemID string) error {
	err := c.inner.ArchiveProjectItem(ctx, projectID, itemID)
	if err != nil {
		c.invalidateProject(ctx, projectID)
	}
	return err
}

func (c *CachedGHClient) AddLabelToPR(ctx context.Context, prID, labelID string) error {
	err := c.inner.AddLabelToPR(ctx, prID, labelID)
	if err != nil {
		c.invalidateLabel(ctx, labelID)
	}
	return err
}

func (c *CachedGHClient) RemoveLabelFromPR(ctx context.Context, prID, labelID string) error {
	err := c.inner.RemoveLabelFromPR(ctx, prID, labelID)
	if err != nil {
		c.invalidateLabel(ctx, labelID)
	}
	return err
}

// Pass-through methods (never cached).
func (c *CachedGHClient) AddProjectItem(ctx context.Context, owner, board, url string) error {
	return c.inner.AddProjectItem(ctx, owner, board, url)
}
func (c *CachedGHClient) GetContentID(ctx context.Context, url string) (string, error) {
	return c.inner.GetContentID(ctx, url)
}
func (c *CachedGHClient) GetProjectItemsWithState(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
	return c.inner.GetProjectItemsWithState(ctx, owner, board, limit)
}
func (c *CachedGHClient) GetIssuesAndPulls(ctx context.Context, repo string, limit int) ([]string, []PullRequestDetail, error) {
	return c.inner.GetIssuesAndPulls(ctx, repo, limit)
}
func (c *CachedGHClient) GetRepositories(ctx context.Context, owner string, limit int) ([]string, error) {
	return c.inner.GetRepositories(ctx, owner, limit)
}
func (c *CachedGHClient) GetToArchiveItems(ctx context.Context, owner, board string, limit int) ([]ProjectItem, error) {
	return c.inner.GetToArchiveItems(ctx, owner, board, limit)
}
func (c *CachedGHClient) AddCommentToPR(ctx context.Context, prID, body string) error {
	return c.inner.AddCommentToPR(ctx, prID, body)
}
