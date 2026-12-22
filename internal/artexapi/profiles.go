package artexapi

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"time"
)

// ProfileModelsTTL is how long ProfileModels serves a fetched list.
const ProfileModelsTTL = 60 * time.Second

// profileModelsCache holds the last GET /api/llm/profiles answer, reduced to
// profile id → model string.
type profileModelsCache struct {
	models  map[int64]string
	fetched time.Time
}

// ProfileModels maps every ARTEX LLM profile id to its model string, from
// GET /api/llm/profiles. Agent profiles are recognised by their model
// (agent or agent:<label>), so artex_task_create can tell the caller's own
// agent profile from another agent's. The answer is cached for
// ProfileModelsTTL; errors are not cached. Only each profile's id and model
// are decoded: names, endpoints, key hints and the rest of the answer are
// not kept. The returned map is the caller's to modify.
func (cl *Client) ProfileModels(ctx context.Context) (map[int64]string, error) {
	cl.profilesMu.Lock()
	defer cl.profilesMu.Unlock()
	now := cl.c.now()
	if c := cl.profiles; c != nil && now.Sub(c.fetched) < ProfileModelsTTL && !now.Before(c.fetched) {
		return maps.Clone(c.models), nil
	}
	resp, err := cl.c.do(ctx, "GET", "/api/llm/profiles", nil, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Profiles []struct {
			ID    ID     `json:"id"`
			Model string `json:"model"`
		} `json:"profiles"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("artexapi: decode GET /api/llm/profiles: %w", err)
	}
	models := make(map[int64]string, len(out.Profiles))
	for _, p := range out.Profiles {
		if p.ID <= 0 {
			return nil, fmt.Errorf("artexapi: GET /api/llm/profiles: a profile without an id")
		}
		models[int64(p.ID)] = p.Model
	}
	cl.profiles = &profileModelsCache{models: models, fetched: now}
	return maps.Clone(models), nil
}
