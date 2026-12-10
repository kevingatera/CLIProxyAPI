package claude

import (
	"context"
	"net/http"
	"testing"
)

// profileClient serves one profile body and a fixed token response.
func profileClient(profile string) *ClaudeAuth {
	return &ClaudeAuth{httpClient: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		switch req.URL.String() {
		case RefreshTokenURL:
			return jsonResponse(req, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`), nil
		case ProfileURL:
			return jsonResponse(req, profile), nil
		}
		return jsonResponse(req, `{}`), nil
	})}}
}

const maxProfile = `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
	"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org","organization_type":"claude_max","rate_limit_tier":"default_claude_max_5x"}}`

const planlessProfile = `{"account":{"uuid":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","email":"user@example.com"},
	"organization":{"uuid":"bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb","name":"Example Org"}}`

func TestFetchOAuthProfileReadsPlanFields(t *testing.T) {
	profile, err := profileClient(maxProfile).FetchOAuthProfile(context.Background(), "access")
	if err != nil {
		t.Fatal(err)
	}
	if profile.Organization.OrganizationType != "claude_max" || profile.Organization.RateLimitTier != "default_claude_max_5x" {
		t.Fatalf("plan fields = %q/%q", profile.Organization.OrganizationType, profile.Organization.RateLimitTier)
	}
}

// A refresh whose profile names no plan must clear the stored plan, so a downgraded account is not
// weighted by its old tier.
func TestRefreshTokensCarryPlanAndClearItWhenProfileOmitsIt(t *testing.T) {
	resetClaudeRefreshState()
	defer resetClaudeRefreshState()
	storage := &ClaudeTokenStorage{OrganizationType: "claude_max", RateLimitTier: "default_claude_max_5x"}

	td, err := profileClient(maxProfile).RefreshTokens(context.Background(), "refresh-a")
	if err != nil {
		t.Fatal(err)
	}
	if td.OrganizationType != "claude_max" || td.RateLimitTier != "default_claude_max_5x" || !td.ProfileResolved {
		t.Fatalf("refreshed plan = %+v", td)
	}

	td, err = profileClient(planlessProfile).RefreshTokens(context.Background(), "refresh-b")
	if err != nil {
		t.Fatal(err)
	}
	(&ClaudeAuth{}).UpdateTokenStorage(storage, td)
	if storage.OrganizationType != "" || storage.RateLimitTier != "" {
		t.Fatalf("stale plan survived a profile that names none: %+v", storage)
	}
}

// A failed profile lookup says nothing about the plan, so the stored one stays.
func TestUpdateTokenStorageKeepsPlanWhenProfileLookupFailed(t *testing.T) {
	storage := &ClaudeTokenStorage{OrganizationType: "claude_max", RateLimitTier: "default_claude_max_5x"}
	(&ClaudeAuth{}).UpdateTokenStorage(storage, &ClaudeTokenData{AccessToken: "a", RefreshToken: "r"})
	if storage.OrganizationType != "claude_max" || storage.RateLimitTier != "default_claude_max_5x" {
		t.Fatalf("plan lost on failed lookup: %+v", storage)
	}
}
