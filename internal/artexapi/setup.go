package artexapi

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"artex-mcp/internal/config"
)

// Setup is the setup-only ARTEX client (plan §6.13): it manages LLM profiles
// and nothing else. Its allowlist is separate from the runtime one, so the
// server can never create or delete profiles.
type Setup struct{ c *conn }

// NewSetup returns a setup client. It logs in lazily, on the first call.
func NewSetup(o Options) (*Setup, error) {
	c, err := newConn(o, setupRoutes)
	if err != nil {
		return nil, err
	}
	return &Setup{c: c}, nil
}

// Close logs the session out.
func (s *Setup) Close(ctx context.Context) { s.c.close(ctx) }

// Profile is an LLM profile as GET /api/llm/profiles lists it. ARTEX never
// returns the key; APIKeyHint is its last four characters after "…", which
// setup verify compares with the model-port key.
type Profile struct {
	ID                  ID     `json:"id"`
	Name                string `json:"name"`
	Format              string `json:"format"`
	BaseURL             string `json:"base_url"`
	Model               string `json:"model"`
	APIKeyHint          string `json:"api_key_hint"`
	IsDefault           bool   `json:"is_default"`
	PoolExclude         bool   `json:"pool_exclude"`
	Streaming           bool   `json:"streaming"`
	SessionHeaderKey    string `json:"session_header_key"`
	SessionHeaderMode   string `json:"session_header_mode"`
	SessionRecoveryMode string `json:"session_recovery_mode"`
	PromptCacheKeyMode  string `json:"prompt_cache_key_mode"`
}

// Profiles lists every LLM profile.
func (s *Setup) Profiles(ctx context.Context) ([]Profile, error) {
	resp, err := s.c.do(ctx, "GET", "/api/llm/profiles", nil, nil)
	if err != nil {
		return nil, err
	}
	var out struct {
		Profiles []Profile `json:"profiles"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("artexapi: decode GET /api/llm/profiles: %w", err)
	}
	return out.Profiles, nil
}

// ProfileSpec describes a profile to create. APIKey is the model-port key
// ARTEX will send as its bearer token.
type ProfileSpec struct {
	Name             string
	BaseURL          string // e.g. http://artex-mcp:8790/v1
	Model            string // agent:<label>, agent or upstream
	APIKey           config.Secret
	SessionHeaderKey string // X-Artex-Session
	ContextWindowK   int    // 0 = ARTEX default
	PoolExclude      bool   // keep the profile out of failover chains
}

// CreateProfile creates an OpenAI-format, streaming profile and returns its id.
// The session header is sent in "custom" mode, with session recovery and
// prompt-cache keys off.
func (s *Setup) CreateProfile(ctx context.Context, p ProfileSpec) (int64, error) {
	if strings.TrimSpace(p.Name) == "" || p.BaseURL == "" || p.Model == "" || !p.APIKey.IsSet() {
		return 0, fmt.Errorf("artexapi: profile name, base URL, model and key are required")
	}
	body := map[string]any{
		"name":                  p.Name,
		"format":                "openai",
		"base_url":              p.BaseURL,
		"model":                 p.Model,
		"api_key":               p.APIKey.Value(),
		"streaming":             true,
		"pool_exclude":          p.PoolExclude,
		"context_window_k":      p.ContextWindowK,
		"session_header_key":    p.SessionHeaderKey,
		"session_recovery_mode": "off",
		"prompt_cache_key_mode": "off",
	}
	if p.SessionHeaderKey != "" {
		body["session_header_mode"] = "custom"
	}
	resp, err := s.c.do(ctx, "POST", "/api/llm/profiles", nil, body)
	if err != nil {
		return 0, err
	}
	var out struct {
		ID ID `json:"id"`
	}
	if err := json.Unmarshal(resp.Body, &out); err != nil || out.ID <= 0 {
		return 0, fmt.Errorf("artexapi: POST /api/llm/profiles: malformed answer")
	}
	return int64(out.ID), nil
}

// DeleteProfile deletes a profile. ARTEX answers 409 for the active profile
// or one in use.
func (s *Setup) DeleteProfile(ctx context.Context, id int64) error {
	_, err := s.c.do(ctx, "DELETE", "/api/llm/profiles/"+i64(id), nil, nil)
	return err
}
