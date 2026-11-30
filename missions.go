package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"time"
)

const (
	missionsPath = "/lol-missions/v1/missions"
	readPath     = "/lol-missions/v1/player"
	objectives   = "/lol-objectives/v1/"
)

type leagueClient struct {
	http     *http.Client
	baseURL  string
	password string
}

type httpStatus int

func (s httpStatus) Error() string { return fmt.Sprintf("HTTP %d", s) }

func (c leagueClient) request(ctx context.Context, method, path string, body any, result any) error {
	var data io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		data = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, data)
	if err != nil {
		return err
	}
	req.SetBasicAuth("riot", c.password)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return httpStatus(res.StatusCode)
	}
	if result != nil {
		if res.StatusCode == http.StatusNoContent {
			return httpStatus(res.StatusCode)
		}
		return json.NewDecoder(io.LimitReader(res.Body, 32<<20)).Decode(result)
	}
	return nil
}

type mission struct {
	ID          string `json:"id"`
	New         bool   `json:"isNew"`
	Viewed      *bool  `json:"viewed"`
	Status      string `json:"status"`
	Start       int64  `json:"startTime"`
	End         int64  `json:"endTime"`
	DisplayType string `json:"displayType"`
	Display     struct {
		Locations []string `json:"locations"`
	} `json:"display"`
}

func (m mission) countsTowardBadge() bool {
	if m.Viewed == nil || *m.Viewed || (m.DisplayType != "ALWAYS" && m.DisplayType != "AFTER_COMPLETION") || len(m.Display.Locations) == 0 {
		return false
	}
	for _, location := range m.Display.Locations {
		switch location {
		case "NPE_REWARDS_LEVEL_UP", "NPE_REWARDS_DAILY_PLAY", "NPE_CHALLENGE_PROGRESS":
			return false
		}
	}
	switch m.Status {
	case "PENDING", "UPCOMING", "REWARDS_PENDING":
		return true
	}
	return false
}

type objectiveGroup struct {
	Categories []struct {
		Start int64 `json:"startDate"`
		End   int64 `json:"endDate"`
		Lists []struct {
			Start    int64     `json:"startDate"`
			End      int64     `json:"endDate"`
			Missions []mission `json:"missions"`
		} `json:"objectives"`
	} `json:"objectivesCategories"`
}

type notificationSnapshot struct {
	badge int
	ids   map[string]struct{}
}

func (c leagueClient) readNotifications(ctx context.Context) (notificationSnapshot, error) {
	var tracked []mission
	if err := c.request(ctx, http.MethodGet, missionsPath, nil, &tracked); err != nil {
		return notificationSnapshot{}, fmt.Errorf("reading the mission list: %w", err)
	}
	if tracked == nil {
		return notificationSnapshot{}, errors.New("League returned no mission list yet")
	}
	now := time.Now().UnixMilli()
	visible := notificationSnapshot{ids: make(map[string]struct{})}
	for _, m := range tracked {
		if m.ID != "" && m.New && m.Start <= now && now <= m.End && m.countsTowardBadge() {
			visible.badge++
			visible.ids[m.ID] = struct{}{}
		}
	}
	for _, tab := range []string{"lol", "tft", "jade"} {
		var groups []objectiveGroup
		err := c.request(ctx, http.MethodGet, objectives+"objectives/"+tab, nil, &groups)
		if errors.Is(err, httpStatus(http.StatusNotFound)) || errors.Is(err, httpStatus(http.StatusNoContent)) {
			continue // The client can omit a tab that has no active content.
		}
		if err != nil {
			return notificationSnapshot{}, fmt.Errorf("reading the %s objectives: %w", tab, err)
		}
		for _, group := range groups {
			for _, category := range group.Categories {
				if now < category.Start || now > category.End {
					continue
				}
				for _, list := range category.Lists {
					if now < list.Start || now > list.End {
						continue
					}
					for _, m := range list.Missions {
						if m.ID == "" || !m.New || now < m.Start || now > m.End {
							continue
						}
						switch m.Status {
						case "PENDING", "UPCOMING", "SELECT_REWARDS", "COMPLETED", "REWARDS_PENDING":
							visible.ids[m.ID] = struct{}{}
						}
					}
				}
			}
		}
	}
	return visible, nil
}

func (c leagueClient) markViewed(ctx context.Context, unread notificationSnapshot) error {
	ids := make([]string, 0, len(unread.ids))
	for id := range unread.ids {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return c.request(ctx, http.MethodPut, readPath, struct {
		MissionIDs []string `json:"missionIds"`
		SeriesIDs  []string `json:"seriesIds"`
	}{MissionIDs: ids, SeriesIDs: []string{}}, nil)
}

func clearNotifications(ctx context.Context, c leagueClient, checkOnly bool) (string, error) {
	var ready bool
	if err := c.request(ctx, http.MethodGet, objectives+"ready", nil, &ready); err != nil {
		return "", fmt.Errorf("checking whether League is ready: %w", err)
	}
	if !ready {
		return "", errors.New("League is still loading objectives. Wait for the signed-in home screen and try again")
	}
	before, err := c.readNotifications(ctx)
	if err != nil {
		return "", err
	}
	if checkOnly {
		return fmt.Sprintf("Toolbar badge: %d\nUnread missions and objectives: %d", before.badge, len(before.ids)), nil
	}
	if len(before.ids) == 0 {
		return "League reports no unread mission notifications.", nil
	}
	if err := c.markViewed(ctx, before); err != nil {
		return "", fmt.Errorf("couldn't confirm League accepted the mark-as-viewed request: %w", err)
	}
	var after notificationSnapshot
	for _, delay := range []time.Duration{0, 300 * time.Millisecond, 700 * time.Millisecond, 1500 * time.Millisecond, 3 * time.Second} {
		select {
		case <-ctx.Done():
			return "", errors.New("League accepted the update, but verification timed out")
		case <-time.After(delay):
		}
		after, err = c.readNotifications(ctx)
		if err != nil {
			return "", fmt.Errorf("League accepted the update, but the result couldn't be verified: %w", err)
		}
		if len(after.ids) == 0 {
			return fmt.Sprintf("Unread mission notifications cleared.\nToolbar badge: %d to 0.", before.badge), nil
		}
	}
	return "", fmt.Errorf("League accepted the update but still reports %d unread mission(s) and a toolbar badge of %d", len(after.ids), after.badge)
}
