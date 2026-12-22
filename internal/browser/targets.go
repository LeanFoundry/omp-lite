package browser

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
)

// ErrNoTarget reports that no tab can be reused safely.
var ErrNoTarget = errors.New("browser: no reusable tab")

// SelectOptions describes which tab the task may adopt. Creation is opt-in;
// a task that only needs to observe pages must never open a tab.
type SelectOptions struct {
	ManagedTargetID string
	PageURL         string
	PageURLContains string
	TabName         string
	AllowCreate     bool
	CreateURL       string
}

// Selection records the chosen tab and why it is safe to drive.
type Selection struct {
	Target         TargetInfo
	Created        bool
	Owned          bool
	SafeToNavigate bool
	MatchedBy      string
	Reason         string
}

// ChooseTarget picks a tab without touching Chrome. Order: recorded managed
// target id, requested page URL, requested tab name, an empty tab. It never
// falls back to an unrelated user tab.
func ChooseTarget(targets []TargetInfo, opts SelectOptions) (*Selection, error) {
	if opts.ManagedTargetID != "" {
		for _, target := range targets {
			if target.ID == opts.ManagedTargetID && isPage(target) {
				return &Selection{
					Target:         target,
					SafeToNavigate: true,
					MatchedBy:      "targetId",
					Reason:         "recorded managed target",
				}, nil
			}
		}
	}
	if opts.PageURL != "" {
		for _, target := range targets {
			if isPage(target) && target.URL == opts.PageURL {
				return &Selection{
					Target:         target,
					SafeToNavigate: true,
					MatchedBy:      "url",
					Reason:         "target already shows the requested URL",
				}, nil
			}
		}
	}
	if opts.PageURLContains != "" {
		for _, target := range targets {
			if isPage(target) && strings.Contains(target.URL, opts.PageURLContains) {
				return &Selection{
					Target:         target,
					SafeToNavigate: true,
					MatchedBy:      "urlContains",
					Reason:         "target URL contains the requested fragment",
				}, nil
			}
		}
	}
	if opts.TabName != "" {
		for _, target := range targets {
			if isPage(target) && target.Title == opts.TabName {
				return &Selection{
					Target:         target,
					SafeToNavigate: true,
					MatchedBy:      "tabName",
					Reason:         "target title matches the requested tab name",
				}, nil
			}
		}
	}
	for _, target := range targets {
		if isPage(target) && isEmptyTab(target) {
			return &Selection{
				Target:         target,
				SafeToNavigate: true,
				MatchedBy:      "empty",
				Reason:         "reusing an empty tab",
			}, nil
		}
	}
	return nil, ErrNoTarget
}

func isPage(target TargetInfo) bool {
	return target.Type == "" || target.Type == "page"
}

func isEmptyTab(target TargetInfo) bool {
	url := strings.TrimSpace(target.URL)
	switch url {
	case "", "about:blank", "chrome://newtab/", "chrome://new-tab-page/", "chrome://new-tab-page-third-party/":
		return true
	}
	return strings.HasPrefix(url, "chrome://newtab")
}

// AcquireTarget chooses a tab and, only when allowed and necessary, creates a
// dedicated background tab. The returned Selection names the owned tab.
func (c *Client) AcquireTarget(ctx context.Context, opts SelectOptions) (*Selection, error) {
	targets, err := c.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	selection, err := ChooseTarget(targets, opts)
	if err == nil {
		return selection, nil
	}
	if !errors.Is(err, ErrNoTarget) {
		return nil, err
	}
	if !opts.AllowCreate {
		return nil, fmt.Errorf("%w: %d open targets and none match the managed id, requested URL, tab name or an empty tab; refusing to navigate an unrelated user tab", ErrNoTarget, len(targets))
	}
	createURL := opts.CreateURL
	if createURL == "" {
		createURL = "about:blank"
	}
	target, err := c.CreateTarget(ctx, createURL)
	if err != nil {
		return nil, fmt.Errorf("browser: create dedicated tab: %w", err)
	}
	return &Selection{
		Target:         target,
		Created:        true,
		Owned:          true,
		SafeToNavigate: true,
		MatchedBy:      "created",
		Reason:         "created a dedicated tab",
	}, nil
}

// requireTarget returns the open tab a caller named; no other tab replaces it.
func (c *Client) requireTarget(ctx context.Context, targetID string) (*Selection, error) {
	targets, err := c.ListTargets(ctx)
	if err != nil {
		return nil, err
	}
	for _, target := range targets {
		if target.ID == targetID && isPage(target) {
			return &Selection{Target: target, SafeToNavigate: true, MatchedBy: "targetId", Reason: "requested target"}, nil
		}
	}
	return nil, fmt.Errorf("%w: no open tab has targetId %q", ErrNoTarget, targetID)
}

// Tabs tracks target ids created by this process. Only recorded ids are
// eligible for cleanup; adopted user tabs are never closed here.
type Tabs struct {
	mu      sync.Mutex
	created map[string]struct{}
}

// NewTabs returns an empty ownership set.
func NewTabs() *Tabs { return &Tabs{created: make(map[string]struct{})} }

// Record marks a target as created by this task.
func (t *Tabs) Record(targetID string) {
	if targetID == "" {
		return
	}
	t.mu.Lock()
	if t.created == nil {
		t.created = make(map[string]struct{})
	}
	t.created[targetID] = struct{}{}
	t.mu.Unlock()
}

// Release forgets a target, for example after the user adopts it as managed.
func (t *Tabs) Release(targetID string) {
	t.mu.Lock()
	delete(t.created, targetID)
	t.mu.Unlock()
}

// Owns reports whether targetID was created by this task.
func (t *Tabs) Owns(targetID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	_, ok := t.created[targetID]
	return ok
}

// List returns the currently owned target ids.
func (t *Tabs) List() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	ids := make([]string, 0, len(t.created))
	for id := range t.created {
		ids = append(ids, id)
	}
	return ids
}

// CloseOwned closes every target this task created and still owns. Targets
// that Chrome already closed are forgotten. It returns the ids it closed.
func (t *Tabs) CloseOwned(ctx context.Context, client *Client) ([]string, error) {
	ids := t.List()
	closed := make([]string, 0, len(ids))
	var joined error
	for _, id := range ids {
		err := client.CloseTarget(ctx, id)
		if err != nil && !targetGone(err) {
			joined = errors.Join(joined, fmt.Errorf("close target %s: %w", id, err))
			continue
		}
		t.Release(id)
		closed = append(closed, id)
	}
	return closed, joined
}

func targetGone(err error) bool {
	var cdpErr *CDPError
	if errors.As(err, &cdpErr) {
		message := strings.ToLower(cdpErr.Message)
		return strings.Contains(message, "no target") ||
			strings.Contains(message, "not found") ||
			strings.Contains(message, "closed")
	}
	return false
}
