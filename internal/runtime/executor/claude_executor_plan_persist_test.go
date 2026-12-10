package executor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	claudeauth "github.com/router-for-me/CLIProxyAPI/v8/internal/auth/claude"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	fileauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/auth"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

// savedClaudeAuthFile persists auth through the real file store and returns the JSON on disk.
func savedClaudeAuthFile(t *testing.T, auth *cliproxyauth.Auth) map[string]any {
	t.Helper()
	dir := t.TempDir()
	store := fileauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	path, err := store.Save(context.Background(), auth)
	if err != nil {
		t.Fatalf("Save() error = %v", err)
	}
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var saved map[string]any
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	return saved
}

func claudeAuthWithStoredPlan() *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:       "claude-persist.json",
		FileName: "claude-persist.json",
		Provider: "claude",
		Storage: &claudeauth.ClaudeTokenStorage{
			AccessToken: "old-access", RefreshToken: "old-refresh",
			OrganizationType: "claude_max", RateLimitTier: "default_claude_max_5x",
		},
		Metadata: map[string]any{
			"type": "claude", "refresh_token": "old-refresh",
			"organization_type": "claude_max", "rate_limit_tier": "default_claude_max_5x",
		},
	}
}

// A refresh whose profile names no plan clears the plan on disk, not only in runtime metadata.
// The token storage also carries the plan fields and is what gets serialized first.
func TestClaudeExecutorRefreshClearedPlanSurvivesPersistence(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
		return &claudeauth.ClaudeTokenData{AccessToken: "new-access", RefreshToken: "new-refresh", ProfileResolved: true}, nil
	}
	refreshed, err := executor.Refresh(context.Background(), claudeAuthWithStoredPlan())
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}

	saved := savedClaudeAuthFile(t, refreshed)
	for _, key := range []string{"organization_type", "rate_limit_tier"} {
		if value, stale := saved[key]; stale {
			t.Fatalf("%s = %v was rewritten to disk after the profile named no plan", key, value)
		}
	}
}

// A refresh whose profile lookup failed says nothing about the plan, so the stored one stays.
func TestClaudeExecutorRefreshWithoutProfileKeepsPlanOnDisk(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
		return &claudeauth.ClaudeTokenData{AccessToken: "new-access", RefreshToken: "new-refresh"}, nil
	}
	refreshed, err := executor.Refresh(context.Background(), claudeAuthWithStoredPlan())
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}

	saved := savedClaudeAuthFile(t, refreshed)
	if saved["organization_type"] != "claude_max" || saved["rate_limit_tier"] != "default_claude_max_5x" {
		t.Fatalf("plan lost after a failed profile lookup: %v", saved)
	}
}

// Without a profile, a token response naming a different organization type must not leave the old
// type's tier on disk.
func TestClaudeExecutorRefreshWithoutProfileDropsTierOfOldType(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthTokenRefresher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.ClaudeTokenData, error) {
		return &claudeauth.ClaudeTokenData{AccessToken: "new-access", RefreshToken: "new-refresh", OrganizationType: "claude_pro"}, nil
	}
	refreshed, err := executor.Refresh(context.Background(), claudeAuthWithStoredPlan())
	if err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}

	saved := savedClaudeAuthFile(t, refreshed)
	if saved["organization_type"] != "claude_pro" {
		t.Fatalf("organization_type = %v, want claude_pro", saved["organization_type"])
	}
	if tier, stale := saved["rate_limit_tier"]; stale {
		t.Fatalf("rate_limit_tier = %v belongs to the old organization type", tier)
	}
}

// PrepareRequestAuth is the other path that clears the plan.
func TestClaudeExecutorPrepareRequestAuthClearedPlanSurvivesPersistence(t *testing.T) {
	executor := NewClaudeExecutor(&config.Config{})
	executor.oauthProfileFetcher = func(context.Context, *cliproxyauth.Auth, string) (*claudeauth.OAuthProfile, error) {
		profile := &claudeauth.OAuthProfile{}
		profile.Account.UUID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
		return profile, nil
	}
	auth := claudeAuthWithStoredPlan()
	auth.Attributes = map[string]string{"api_key": "sk-ant-oat-persist"}
	prepared, err := executor.PrepareRequestAuth(context.Background(), auth)
	if err != nil {
		t.Fatalf("PrepareRequestAuth() error = %v", err)
	}

	saved := savedClaudeAuthFile(t, prepared)
	for _, key := range []string{"organization_type", "rate_limit_tier"} {
		if value, stale := saved[key]; stale {
			t.Fatalf("%s = %v was rewritten to disk after the profile named no plan", key, value)
		}
	}
}
