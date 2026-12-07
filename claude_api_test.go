package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func stubClaudeAPI(t *testing.T, cred string, status int, body string) *int {
	t.Helper()
	calls := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		if r.Header.Get("Authorization") != "Bearer tok" || r.Header.Get("anthropic-beta") != "oauth-2025-04-20" || !strings.HasPrefix(r.Header.Get("User-Agent"), "quota-panel/") {
			t.Errorf("unexpected headers %v", r.Header)
		}
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	oldRead, oldURL := readClaudeCredential, claudeUsageEndpoint
	oldRefresh, oldLast := refreshClaudeCredential, claudeLastRefresh
	refreshClaudeCredential = func(context.Context) error { return fmt.Errorf("test refresh failed") }
	claudeLastRefresh = time.Time{}
	t.Cleanup(func() { refreshClaudeCredential, claudeLastRefresh = oldRefresh, oldLast })
	t.Cleanup(func() { readClaudeCredential, claudeUsageEndpoint = oldRead, oldURL })
	readClaudeCredential = func(context.Context) ([]byte, error) { return []byte(cred), nil }
	claudeUsageEndpoint = srv.URL
	return calls
}

func claudeCred(expires time.Time, scopes string) string {
	return fmt.Sprintf(`{"claudeAiOauth":{"accessToken":"tok","refreshToken":"r","expiresAt":%d,"scopes":[%s]}}`, expires.UnixMilli(), scopes)
}

func TestClaudeUsageAPIReportsAccountPercentages(t *testing.T) {
	now := time.Date(2026, 11, 25, 6, 0, 0, 0, time.UTC)
	stubClaudeAPI(t, claudeCred(now.Add(time.Hour), `"user:profile"`), 200,
		`{"five_hour":{"utilization":29.0,"resets_at":"2026-11-25T10:00:00.380999+00:00"},"seven_day":{"utilization":19,"resets_at":"2026-11-29T10:00:00+00:00"},"seven_day_opus":null}`)
	c := claudeConfig{selection: selection{Items: []string{"5h", "week"}}, UsageAPI: true}
	v, err := fetchClaude(context.Background(), c, logCache[claudeEvent]{}, now)
	if err != nil || v["5h"].Percent != 29 || v["week"].Percent != 19 || v["5h"].Estimated || !v["week"].Reset.Equal(time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)) {
		t.Fatal(v, err)
	}
}

func TestClaudeUsageAPIFailures(t *testing.T) {
	now := time.Date(2026, 11, 25, 6, 0, 0, 0, time.UTC)
	c := claudeConfig{selection: selection{Items: []string{"5h", "week"}}, UsageAPI: true}
	for name, tc := range map[string]struct {
		cred   string
		status int
		body   string
		want   string
		called bool
	}{
		"expired sign-in": {claudeCred(now.Add(-time.Minute), `"user:profile"`), 200, `{}`, "expired", false},
		"missing scope":   {claudeCred(now.Add(time.Hour), `"user:inference"`), 200, `{}`, "scope", false},
		"rejected":        {claudeCred(now.Add(time.Hour), `"user:profile"`), 401, `{}`, "401", true},
		"null window":     {claudeCred(now.Add(time.Hour), `"user:profile"`), 200, `{"five_hour":{"utilization":3,"resets_at":"2026-11-25T10:00:00Z"},"seven_day":null}`, "week: not reported", true},
	} {
		t.Run(name, func(t *testing.T) {
			calls := stubClaudeAPI(t, tc.cred, tc.status, tc.body)
			_, err := fetchClaude(context.Background(), c, logCache[claudeEvent]{}, now)
			if err == nil || !strings.Contains(err.Error(), tc.want) || (*calls > 0) != tc.called {
				t.Fatal(err, *calls)
			}
			if strings.Contains(err.Error(), "tok") {
				t.Fatal("error leaks the token:", err)
			}
		})
	}
}

func TestClaudeUsageAPIFallsBackToConfiguredEstimate(t *testing.T) {
	now := time.Date(2026, 11, 25, 6, 0, 0, 0, time.UTC)
	stubClaudeAPI(t, claudeCred(now.Add(time.Hour), `"user:profile"`), 500, `{}`)
	c := claudeConfig{selection: selection{Items: []string{"5h"}}, UsageAPI: true, ProjectsDir: t.TempDir(), FiveHourTokens: 1000}
	_, err := fetchClaude(context.Background(), c, logCache[claudeEvent]{}, now)
	if err == nil || !strings.Contains(err.Error(), "using the local estimate") || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatal(err)
	}
}

func TestClaudeAuthRecoveryRereadsAndRetries(t *testing.T) {
	now := time.Now()
	for _, unauthorized := range []bool{false, true} {
		t.Run(fmt.Sprint(unauthorized), func(t *testing.T) {
			expiry := now.Add(-time.Minute)
			if unauthorized {
				expiry = now.Add(time.Hour)
			}
			old := claudeCred(expiry, `"user:profile"`)
			fresh := strings.ReplaceAll(claudeCred(now.Add(2*time.Hour), `"user:profile"`), `"tok"`, `"new"`)
			stubClaudeAPI(t, old, 401, `{}`)
			refreshClaudeCredential = func(context.Context) error { t.Error("already rotated, CLI must not run"); return nil }
			reads, retries := 0, 0
			readClaudeCredential = func(context.Context) ([]byte, error) {
				reads++
				if reads == 1 {
					return []byte(old), nil
				}
				return []byte(fresh), nil
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") == "Bearer tok" {
					w.WriteHeader(401)
					return
				}
				if r.Header.Get("Authorization") != "Bearer new" {
					t.Error("unexpected authorization")
				}
				retries++
				fmt.Fprint(w, `{"five_hour":{"utilization":12},"seven_day":{"utilization":34}}`)
			}))
			defer srv.Close()
			claudeUsageEndpoint = srv.URL
			got, err := fetchClaudeUsageAPI(context.Background(), now)
			if err != nil || got["5h"].Percent != 12 || retries != 1 {
				t.Fatalf("recovery failed: %v, retries=%d", err, retries)
			}
		})
	}
}

func TestClaudeAuthRecoveryInvokesCLIOnceAndRetries(t *testing.T) {
	for _, status := range []int{200, 401} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			now := time.Now()
			expiry := now.Add(-time.Minute)
			if status == 401 {
				expiry = now.Add(time.Hour)
			}
			old := claudeCred(expiry, `"user:profile"`)
			fresh := strings.ReplaceAll(claudeCred(now.Add(time.Hour), `"user:profile"`), `"tok"`, `"new"`)
			stubClaudeAPI(t, old, status, `{}`)
			current := old
			calls := 0
			refreshClaudeCredential = func(context.Context) error {
				calls++
				current = fresh
				return fmt.Errorf("CLI model request failed after refresh")
			}
			readClaudeCredential = func(context.Context) ([]byte, error) { return []byte(current), nil }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer new" {
					w.WriteHeader(401)
					return
				}
				fmt.Fprint(w, `{"five_hour":{"utilization":10},"seven_day":{"utilization":20}}`)
			}))
			defer srv.Close()
			claudeUsageEndpoint = srv.URL
			var wg sync.WaitGroup
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func() {
					defer wg.Done()
					got, err := fetchClaudeUsageAPI(context.Background(), now)
					if err != nil || got["5h"].Percent != 10 {
						t.Errorf("failed recovery: %v", err)
					}
				}()
			}
			wg.Wait()
			if calls != 1 {
				t.Fatalf("%d refresh attempts", calls)
			}
		})
	}
}

func TestClaudeAuthRecoveryFailureCooldownAndFallback(t *testing.T) {
	now := time.Now()
	stubClaudeAPI(t, claudeCred(now.Add(-time.Minute), `"user:profile"`), 200, `{}`)
	attempts := 0
	refreshClaudeCredential = func(context.Context) error { attempts++; return fmt.Errorf("test secret from CLI must not leak") }
	c := claudeConfig{selection: selection{Items: []string{"5h"}}, UsageAPI: true, ProjectsDir: t.TempDir(), FiveHourTokens: 1000}
	writeFixture(t, filepath.Join(c.ProjectsDir, "usage.jsonl"), fmt.Sprintf(`{"type":"assistant","timestamp":%q,"message":{"id":"test","model":"haiku","usage":{"input_tokens":10,"output_tokens":2}}}`+"\n", now.Add(-time.Minute).UTC().Format(time.RFC3339)))
	for i := 0; i < 2; i++ {
		got, err := fetchClaude(context.Background(), c, logCache[claudeEvent]{}, now)
		if !errors.Is(err, errClaudeAuthRecovery) || strings.Contains(err.Error(), "test secret") || !got["5h"].Estimated {
			t.Fatalf("unexpected fallback: %v %v", got, err)
		}
	}
	if attempts != 1 {
		t.Fatalf("expected one refresh attempt, got %d", attempts)
	}
	cfg := config{Claude: c}
	ps, errs := newSources().collect(context.Background(), cfg, []panel{{ID: "claude", Keys: []string{"5h"}}}, now)
	if ps[0].FetchFailed || !errors.Is(errs[0], errClaudeAuthRecovery) {
		t.Fatal("recoverable auth error should be diagnostic only")
	}
}

func TestClaudeAuthRecoverySkipsUnavailableRefreshToken(t *testing.T) {
	now := time.Now()
	for _, raw := range []string{
		strings.ReplaceAll(claudeCred(now.Add(-time.Minute), `"user:profile"`), `"refreshToken":"r",`, ``),
		strings.ReplaceAll(claudeCred(now.Add(-time.Minute), `"user:profile"`), `"refreshToken":"r",`, fmt.Sprintf(`"refreshToken":"r","refreshTokenExpiresAt":%d,`, now.Add(-time.Minute).UnixMilli())),
	} {
		t.Run("unavailable", func(t *testing.T) {
			stubClaudeAPI(t, raw, 200, `{}`)
			refreshClaudeCredential = func(context.Context) error { t.Error("unexpected refresh"); return nil }
			_, err := fetchClaudeUsageAPI(context.Background(), now)
			if !errors.Is(err, errClaudeExpired) {
				t.Fatal(err)
			}
		})
	}
}

func TestClaudeRefreshEnvironmentExcludesOverrides(t *testing.T) {
	got := claudeRefreshEnvironment([]string{"PATH=/bin", "HOME=/tmp/test", "CLAUDE_CONFIG_DIR=/tmp/config", "ANTHROPIC_API_KEY=synthetic", "CLAUDE_CODE_OAUTH_TOKEN=synthetic", "ANTHROPIC_BASE_URL=https://example.invalid", "CLAUDECODE=1", "DEBUG=1", "LC_ALL=C"})
	want := []string{"DISABLE_AUTOUPDATER=1", "PATH=/bin", "HOME=/tmp/test", "CLAUDE_CONFIG_DIR=/tmp/config", "LC_ALL=C"}
	if !slices.Equal(got, want) {
		t.Fatal("unexpected child environment")
	}
}
