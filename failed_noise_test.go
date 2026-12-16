package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/265866/claude-keep-rolling/internal/rolling"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

func claimedIDs(r *roller, accounts []pluginapi.HostAuthFileEntry, settings rolling.Settings, now time.Time) []string {
	var ids []string
	for _, account := range r.claimDue(accounts, settings, now) {
		ids = append(ids, account.ID)
	}
	return ids
}

func TestClaimDueWaitsForHostCooldown(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r := newRoller()
	r.states["cooling"] = &accountState{NextPingAt: now.Add(-time.Minute)}
	accounts := []pluginapi.HostAuthFileEntry{{ID: "cooling", NextRetryAfter: now.Add(10 * time.Minute)}}
	settings := rolling.Settings{Accounts: []string{"cooling"}}

	if got := claimedIDs(r, accounts, settings, now); len(got) != 0 {
		t.Fatalf("an account the host is cooling down was claimed: %v", got)
	}
	if state := r.states["cooling"]; state.Pinging || !state.NextPingAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("skipping for a host cooldown must not touch the saved schedule: %+v", state)
	}
	// The host cooldown also covers the reset buffer after NextRetryAfter.
	if got := claimedIDs(r, accounts, settings, now.Add(10*time.Minute+30*time.Second)); len(got) != 0 {
		t.Fatalf("claimed inside the reset buffer: %v", got)
	}
	// The host lifting the cooldown early takes effect on the very next round.
	accounts[0].NextRetryAfter = time.Time{}
	if got := claimedIDs(r, accounts, settings, now); !slices.Equal(got, []string{"cooling"}) {
		t.Fatalf("claimed %v after the cooldown lifted, want [cooling]", got)
	}
}

func TestClaimDueIgnoresPastHostCooldown(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	r := newRoller()
	r.states["past"] = &accountState{NextPingAt: now}
	r.states["later"] = &accountState{NextPingAt: now.Add(time.Hour)}
	accounts := []pluginapi.HostAuthFileEntry{
		{ID: "past", NextRetryAfter: now.Add(-2 * time.Minute)},
		{ID: "empty"},
		{ID: "later", NextRetryAfter: now.Add(-time.Hour)},
	}
	settings := rolling.Settings{Accounts: []string{"past", "empty", "later"}}
	// Same picks as v0.4.5: a past or empty NextRetryAfter changes nothing.
	if got, want := claimedIDs(r, accounts, settings, now), []string{"past", "empty"}; !slices.Equal(got, want) {
		t.Fatalf("claimed %v, want %v", got, want)
	}
}

func TestOrgOAuthDeniedStopsBackoffPings(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	msg := `HTTP 403: {"type":"error","error":{"type":"permission_error","message":"OAuth authentication is currently not allowed for this organization.","details":{"error_code":"oauth_not_allowed_for_organization"}},"request_id":"req_x"}`
	failure := rolling.ParseFailure(403, msg)
	if failure.Wait != rolling.WaitOrgOAuthDenied {
		t.Fatalf("Wait = %q, want org_oauth_denied", failure.Wait)
	}
	for failures := 1; failures <= 3; failures++ {
		next := rolling.NextPing(rolling.Outcome{At: at, Failures: failures, Failure: failure})
		if want := at.Add(rolling.MaxFailureBackoff); !next.Equal(want) {
			t.Fatalf("after %d failures next = %s, want %s", failures, next, want)
		}
	}
	// An ordinary 403 still backs off step by step.
	plain := rolling.ParseFailure(403, `HTTP 403: {"error":{"message":"forbidden"}}`)
	if plain.Wait != rolling.WaitNone {
		t.Fatalf("plain 403 Wait = %q", plain.Wait)
	}
	if next := rolling.NextPing(rolling.Outcome{At: at, Failures: 1, Failure: plain}); !next.Equal(at.Add(rolling.RetryAfterFailure)) {
		t.Fatalf("plain 403 next = %s", next)
	}
}

func TestModelCooldownWaitsForReset(t *testing.T) {
	at := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	msg := `HTTP 429: {"error":{"code":"model_cooldown","message":"All credentials for model claude-haiku-4-5 are cooling down","model":"claude-haiku-4-5","reset_time":"1h0m0s","reset_seconds":3600,"provider":"claude"}}`
	failure := rolling.ParseFailure(429, msg)
	if failure.Wait != rolling.WaitModelCooldown || failure.ResetIn != time.Hour {
		t.Fatalf("failure = %+v", failure)
	}
	next := rolling.NextPing(rolling.Outcome{At: at, Failures: 1, Failure: failure})
	if want := at.Add(time.Hour + rolling.ResetBuffer); !next.Equal(want) {
		t.Fatalf("next = %s, want %s", next, want)
	}
	// A short cooldown never pulls the retry earlier than the normal backoff.
	short := rolling.Failure{Wait: rolling.WaitModelCooldown, ResetIn: time.Minute}
	if next := rolling.NextPing(rolling.Outcome{At: at, Failures: 1, Failure: short}); !next.Equal(at.Add(rolling.RetryAfterFailure)) {
		t.Fatalf("short cooldown next = %s", next)
	}
}

func TestStatusShowsNotRolling(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	saved := keeper
	t.Cleanup(func() { keeper = saved })
	keeper = newRoller()
	keeper.states["off"] = &accountState{NextPingAt: now.Add(time.Hour)}
	keeper.states["on"] = &accountState{NextPingAt: now.Add(time.Hour), Wait: rolling.WaitOrgOAuthDenied}
	settings := rolling.Settings{Accounts: []string{"off", "on"}}

	off := viewAccount(pluginapi.HostAuthFileEntry{ID: "off", Disabled: true, NextRetryAfter: now.Add(time.Hour)}, settings, now)
	if off.Rolling || off.NextPingAt != nil || off.HostCooldownUntil != nil {
		t.Fatalf("an account outside the rotation shows a schedule: %+v", off)
	}
	on := viewAccount(pluginapi.HostAuthFileEntry{ID: "on", NextRetryAfter: now.Add(time.Hour)}, settings, now)
	if !on.Rolling || on.NextPingAt == nil || on.Wait != rolling.WaitOrgOAuthDenied {
		t.Fatalf("rolling account view = %+v", on)
	}
	if on.HostCooldownUntil == nil || !on.HostCooldownUntil.Equal(now.Add(time.Hour+rolling.ResetBuffer)) {
		t.Fatalf("HostCooldownUntil = %v", on.HostCooldownUntil)
	}
}

func TestFailureTextKeepsWholeReply(t *testing.T) {
	body := `{"error":{"code":"model_cooldown","last_upstream_error":"` + strings.Repeat("x", 400) + `","reset_seconds":120}}`
	err := error(&replyError{status: 429, body: body})
	if len(err.Error()) > 320 {
		t.Fatalf("saved error text is not truncated: %d bytes", len(err.Error()))
	}
	if f := rolling.ParseFailure(429, failureText(err)); f.Wait != rolling.WaitModelCooldown || f.ResetIn != 2*time.Minute {
		t.Fatalf("failure from a long reply = %+v", f)
	}
}

func TestRateLimitIsQuotaWait(t *testing.T) {
	msg := `HTTP 429: {"type":"error","error":{"type":"rate_limit_error","message":"This request would exceed your account's rate limit. Please try again later."},"request_id":"req_x"}`
	if got := rolling.ParseFailure(429, msg).Wait; got != rolling.WaitQuotaExhausted {
		t.Fatalf("Wait = %q, want quota_exhausted", got)
	}
	// A cut-off body still counts.
	if got := rolling.ParseFailure(429, msg[:80]).Wait; got != rolling.WaitQuotaExhausted {
		t.Fatalf("truncated Wait = %q", got)
	}
	// CLIProxyAPI's own model cooldown keeps its wait.
	cool := `HTTP 429: {"error":{"code":"model_cooldown","reset_seconds":60}}`
	if got := rolling.ParseFailure(429, cool).Wait; got != rolling.WaitModelCooldown {
		t.Fatalf("model cooldown Wait = %q", got)
	}
}

func TestLearnFromCooldown(t *testing.T) {
	at := time.Date(2026, 12, 16, 22, 31, 0, 0, time.UTC)
	known := rolling.Limits{FiveHour: true, Weekly: true, FiveHourReset: at.Add(-6 * time.Hour)}

	weekly := at.Add(4 * 24 * time.Hour)
	got, ok := rolling.LearnFromCooldown(known, at, weekly)
	if !ok || !got.WeeklyReached() || !got.WeeklyReset.Equal(weekly) {
		t.Fatalf("weekly cooldown learned %+v ok=%v", got, ok)
	}
	if next, waiting := rolling.WeeklyWait(got, at); !waiting || !next.Equal(weekly.Add(rolling.ResetBuffer)) {
		t.Fatalf("WeeklyWait = %s %v", next, waiting)
	}

	window := at.Add(3 * time.Hour)
	got, ok = rolling.LearnFromCooldown(known, at, window)
	if !ok || got.WeeklyReached() || !got.FiveHourReset.Equal(window) {
		t.Fatalf("five-hour cooldown learned %+v ok=%v", got, ok)
	}

	for _, c := range []time.Time{{}, at.Add(-time.Minute), at.Add(5 * time.Minute), at.Add(30 * 24 * time.Hour)} {
		if _, ok := rolling.LearnFromCooldown(known, at, c); ok {
			t.Fatalf("cooldown %s must teach nothing", c)
		}
	}
}

func TestLoadUpgradesOldRateLimitState(t *testing.T) {
	path := filepath.Join(t.TempDir(), stateFileName)
	ping := time.Now().Add(-10 * time.Minute).UTC().Truncate(time.Second)
	next := ping.Add(4*24*time.Hour + rolling.ResetBuffer)
	util := 0.98
	r := newRoller()
	r.statePath = path
	r.loaded = true
	r.states["a"] = &accountState{
		LastPingAt: ping, LastStatus: 429, Mode: rolling.ModeRolling, NextPingAt: next, Failures: 1,
		LastError: `HTTP 429: {"type":"error","error":{"type":"rate_limit_error","message":"limit"}}`,
		Limits:    rolling.Limits{FiveHour: true, Weekly: true, WeeklyUtilization: &util},
	}
	r.saveStateLocked()

	fresh := newRoller()
	fresh.statePath = path
	fresh.loadStateLocked()
	got := fresh.states["a"]
	if got.Wait != rolling.WaitQuotaExhausted || got.Mode != rolling.ModeWeeklyReached || !got.Limits.WeeklyReached() {
		t.Fatalf("upgraded state = %+v", got)
	}
	if !got.NextPingAt.Equal(next) {
		t.Fatalf("next ping moved to %s, want %s", got.NextPingAt, next)
	}
}
