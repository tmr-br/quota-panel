package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
)

// Claude Code keeps its claude.ai sign-in in the macOS Keychain, or in
// .credentials.json elsewhere. The token is only sent to Anthropic's usage
// endpoint and is never logged or written by quota-panel. Claude Code itself
// owns refresh-token rotation and credential-store locking.
const (
	claudeUsageURL      = "https://api.anthropic.com/api/oauth/usage"
	claudeKeychainName  = "Claude Code-credentials"
	claudeRequiredScope = "user:profile"
)

type claudeCredential struct {
	OAuth *struct {
		AccessToken           string   `json:"accessToken"`
		RefreshToken          string   `json:"refreshToken"`
		RefreshTokenExpiresAt *float64 `json:"refreshTokenExpiresAt"`
		ExpiresAt             *float64 `json:"expiresAt"` // Unix milliseconds
		Scopes                []string `json:"scopes"`
	} `json:"claudeAiOauth"`
}

type claudeUsageWindow struct {
	Utilization *float64 `json:"utilization"` // percent used, 0-100
	ResetsAt    *string  `json:"resets_at"`
}

type claudeUsageResponse struct {
	FiveHour *claudeUsageWindow `json:"five_hour"`
	SevenDay *claudeUsageWindow `json:"seven_day"`
}

// Tests replace these to avoid touching the real Keychain or network.
var (
	readClaudeCredential    = loadClaudeCredential
	claudeUsageEndpoint     = claudeUsageURL
	refreshClaudeCredential = launchClaudeRefresh
	claudeAuthMu            sync.Mutex
	claudeLastRefresh       time.Time
)

func loadClaudeCredential(ctx context.Context) ([]byte, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dir = filepath.Join(home, ".claude")
	}
	b, err := os.ReadFile(filepath.Join(dir, ".credentials.json"))
	if err == nil || !errors.Is(err, os.ErrNotExist) || runtime.GOOS != "darwin" {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("no Claude Code sign-in found; run `claude` and log in")
		}
		return b, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "security", "find-generic-password", "-s", claudeKeychainName, "-w").Output()
	if err != nil {
		return nil, errors.New("no Claude Code sign-in in the Keychain; run `claude` and log in")
	}
	return out, nil
}

var errClaudeAuthRecovery = errors.New("Claude authentication temporarily unavailable")
var errClaudeExpired = fmt.Errorf("%w: sign-in expired", errClaudeAuthRecovery)
var errClaudeUnauthorized = fmt.Errorf("%w: usage API rejected sign-in (401)", errClaudeAuthRecovery)

func parseClaudeCredential(raw []byte) (claudeCredential, error) {
	var cred claudeCredential
	if err := json.Unmarshal(raw, &cred); err != nil || cred.OAuth == nil || cred.OAuth.AccessToken == "" {
		return cred, errors.New("unreadable Claude Code sign-in")
	}
	if len(cred.OAuth.Scopes) > 0 && !slices.Contains(cred.OAuth.Scopes, claudeRequiredScope) {
		return cred, fmt.Errorf("Claude Code sign-in lacks the %s scope; run `claude` and log in again", claudeRequiredScope)
	}
	return cred, nil
}

func readParsedClaudeCredential(ctx context.Context) (claudeCredential, error) {
	raw, err := readClaudeCredential(ctx)
	if err != nil {
		return claudeCredential{}, err
	}
	return parseClaudeCredential(raw)
}

func (c claudeCredential) expired(now time.Time) bool {
	return c.OAuth.ExpiresAt != nil && !now.Before(time.UnixMilli(int64(*c.OAuth.ExpiresAt)))
}

// Re-read before launching Claude: another session may already have rotated the
// credential. The CLI owns the cross-process lock and preserves all store fields.
// Serialize this process's attempts and bound repeat failures (including 401s).
func fetchClaudeUsageAPI(ctx context.Context, now time.Time) (readings, error) {
	claudeAuthMu.Lock()
	defer claudeAuthMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	cred, err := readParsedClaudeCredential(ctx)
	if err != nil {
		return nil, err
	}
	out, err := requestClaudeUsage(ctx, now, cred)
	if !errors.Is(err, errClaudeAuthRecovery) {
		return out, err
	}
	originalErr := err
	fresh, readErr := readParsedClaudeCredential(ctx)
	if readErr != nil {
		return nil, originalErr
	}
	if fresh.OAuth.AccessToken != cred.OAuth.AccessToken && !fresh.expired(now) {
		// A concurrent refresh may already have solved it. If the new token is
		// also rejected, let the CLI try its normal recovery once.
		out, err = requestClaudeUsage(ctx, now, fresh)
		if !errors.Is(err, errClaudeAuthRecovery) {
			return out, err
		}
		originalErr = err
	}
	if fresh.OAuth.RefreshToken == "" || (fresh.OAuth.RefreshTokenExpiresAt != nil && !now.Before(time.UnixMilli(int64(*fresh.OAuth.RefreshTokenExpiresAt)))) {
		return nil, originalErr
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if !claudeLastRefresh.IsZero() && time.Since(claudeLastRefresh) < 15*time.Minute {
		return nil, originalErr
	}
	claudeLastRefresh = time.Now()
	// Even if the CLI fails (e.g. quota exceeded), its auth refresh might have
	// succeeded. Always re-read the store; never use the CLI's stdout as a token.
	refreshErr := refreshClaudeCredential(ctx)
	fresh, readErr = readParsedClaudeCredential(ctx)
	if readErr != nil || fresh.expired(time.Now()) {
		return nil, fmt.Errorf("%w; refreshed credential unavailable", originalErr)
	}
	if refreshErr != nil && fresh.OAuth.AccessToken == cred.OAuth.AccessToken {
		return nil, fmt.Errorf("%w; Claude Code refresh did not complete", originalErr)
	}
	return requestClaudeUsage(ctx, now, fresh)
}

func launchClaudeRefresh(ctx context.Context) error {
	// A minimal noninteractive request makes Claude Code run its normal OAuth
	// refresh path. No repository context, tools, MCP or local session recording.
	// The CLI may consume a small amount of quota; never invoke it while auth works.
	dir, err := os.MkdirTemp("", "quota-panel-claude-")
	if err != nil {
		return errors.New("Claude Code authentication refresh could not prepare workspace")
	}
	defer os.RemoveAll(dir)
	_, err = configuredCommandOutput(ctx, 45*time.Second, func(cmd *exec.Cmd) {
		cmd.Dir = dir
		cmd.Env = claudeRefreshEnvironment(os.Environ())
	}, "claude", "-p", "--model", "haiku", "--tools", "", "--strict-mcp-config", "--setting-sources", "", "--settings", `{"disableAllHooks":true}`, "--disable-slash-commands", "--no-chrome", "--no-session-persistence", "--system-prompt", "Reply OK.", "--max-budget-usd", "0.01", "Reply OK.")
	if err != nil {
		return errors.New("Claude Code authentication refresh did not complete")
	}
	return nil
}

// Only pass process basics and the configured credential-store location. In
// particular, API keys, alternate providers, OAuth overrides and debug flags
// from the parent must not override the locally signed-in Claude account.
func claudeRefreshEnvironment(env []string) []string {
	out := []string{"DISABLE_AUTOUPDATER=1"}
	for _, entry := range env {
		key, _, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		switch key {
		case "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "LANG", "CLAUDE_CONFIG_DIR":
			out = append(out, entry)
		default:
			if strings.HasPrefix(key, "LC_") {
				out = append(out, entry)
			}
		}
	}
	return out
}

func requestClaudeUsage(ctx context.Context, now time.Time, cred claudeCredential) (readings, error) {
	if cred.expired(now) {
		return nil, errClaudeExpired
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, claudeUsageEndpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cred.OAuth.AccessToken)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("anthropic-beta", "oauth-2025-04-20")
	req.Header.Set("User-Agent", "quota-panel/"+strings.Fields(version())[0])
	client := *http.DefaultClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("Claude usage API request or response failed")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		return nil, errClaudeUnauthorized
	default:
		return nil, fmt.Errorf("Claude usage API: HTTP %d", resp.StatusCode)
	}
	var body claudeUsageResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&body); err != nil {
		return nil, errors.New("Claude usage API request or response failed")
	}
	out := readings{}
	for key, w := range map[string]*claudeUsageWindow{"5h": body.FiveHour, "week": body.SevenDay} {
		if w == nil || w.Utilization == nil {
			continue
		}
		r := reading{Valid: true, Percent: *w.Utilization}
		if w.ResetsAt != nil {
			reset, err := time.Parse(time.RFC3339Nano, *w.ResetsAt)
			if err != nil {
				return nil, errors.New("Claude usage API: invalid resets_at")
			}
			r.Reset = reset
		}
		if !r.Reset.IsZero() && !r.Reset.After(now) {
			continue
		}
		out[key] = r
	}
	return out, nil
}
