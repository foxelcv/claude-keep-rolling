package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/265866/claude-keep-rolling/internal/rolling"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

const (
	// startupDelay gives the host time to finish loading auths and executors.
	startupDelay = 20 * time.Second
	tickInterval = 30 * time.Second
	// shutdownWait bounds how long shutdown waits for in-flight pings.
	shutdownWait = time.Minute
	// pingMaxTokens keeps the reply tiny. A ping only needs to reach Anthropic to start the window.
	pingMaxTokens = 1
)

var keeper = newRoller()

type accountState struct {
	LastPingAt time.Time
	LastOK     bool
	LastStatus int
	LastError  string
	LastModel  string
	// Limits and Mode come from the last successful ping.
	Limits     rolling.Limits
	Mode       rolling.Mode
	NextPingAt time.Time
	// Failures counts failed pings in a row; it resets on success.
	Failures int `json:",omitempty"`
	// Wait is what the last failed ping waits for (model cooldown, org OAuth denied, used-up quota).
	Wait rolling.Wait `json:",omitempty"`
	// Pinging is runtime-only and never persisted.
	Pinging bool `json:"-"`
}

// stateFileName holds the ping schedule so a host restart or plugin reload does not
// re-ping every account inside a window that is already running.
const stateFileName = "claude-keep-rolling-state.json"

type roller struct {
	mu          sync.Mutex
	settings    rolling.Settings
	configError string
	states      map[string]*accountState
	stopCh      chan struct{}
	// background tracks the loop and its pings so shutdown can wait for host calls to finish.
	background sync.WaitGroup
	// configWarned records that an unreadable host config was already logged.
	configWarned bool
	// loaded records that the persisted schedule was read; statePath overrides its location in tests.
	loaded    bool
	statePath string
}

func newRoller() *roller {
	settings, _ := rolling.ParseSettings(nil)
	return &roller{settings: settings, states: map[string]*accountState{}}
}

// configure applies new settings. Invalid settings keep the previous ones and are reported on the status page.
func (r *roller) configure(settings rolling.Settings, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err != nil {
		r.configError = err.Error()
		return
	}
	r.settings = settings
	r.configError = ""
}

func (r *roller) currentSettings() (rolling.Settings, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settings, r.configError
}

func (r *roller) start() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopCh != nil {
		return
	}
	r.loadStateLocked()
	stop := make(chan struct{})
	r.stopCh = stop
	r.background.Add(1)
	go func() {
		defer r.background.Done()
		r.run(stop)
	}()
}

func (r *roller) stop() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopCh != nil {
		close(r.stopCh)
		r.stopCh = nil
	}
}

// shutdown stops the loop and waits, up to shutdownWait, for background host calls to return.
func (r *roller) shutdown() {
	r.stop()
	done := make(chan struct{})
	go func() {
		r.background.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(shutdownWait):
	}
}

func (r *roller) run(stop <-chan struct{}) {
	timer := time.NewTimer(startupDelay)
	defer timer.Stop()
	for {
		select {
		case <-stop:
			return
		case <-timer.C:
		}
		r.tick(stop, time.Now())
		timer.Reset(tickInterval)
	}
}

// tick starts a ping for every selected, enabled Claude account whose next ping is due.
// Pings run concurrently so one slow account does not hold up the others.
func (r *roller) tick(stop <-chan struct{}, now time.Time) {
	if !r.hostEnablesPlugin() {
		return
	}
	accounts, err := listClaudeAccounts()
	if err != nil {
		hostLog("warn", "listing Claude accounts failed", map[string]any{"error": err.Error()})
		return
	}
	settings, _ := r.currentSettings()
	for _, account := range r.claimDue(accounts, settings, now) {
		select {
		case <-stop:
			r.release(account.ID)
			continue
		default:
		}
		r.background.Add(1)
		go func() {
			defer r.background.Done()
			r.ping(account, settings, false)
		}()
	}
}

// hostEnablesPlugin reads the host config file. If the file cannot be read, as with
// database-backed configs, it assumes the plugin is enabled and logs that once.
func (r *roller) hostEnablesPlugin() bool {
	workDir, _ := os.Getwd()
	path := rolling.HostConfigPath(os.Args, workDir)
	raw, err := os.ReadFile(path)
	var enabled bool
	if err == nil {
		enabled, err = rolling.PluginEnabled(raw, pluginID)
	}
	if err != nil {
		r.mu.Lock()
		warned := r.configWarned
		r.configWarned = true
		r.mu.Unlock()
		if !warned {
			hostLog("warn", "cannot read the host config to check whether the plugin is disabled; pings continue until the host stops the plugin", map[string]any{"path": path, "error": err.Error()})
		}
		return true
	}
	return enabled
}

// claimDue drops state for accounts that no longer exist and marks due accounts as pinging.
func (r *roller) claimDue(accounts []pluginapi.HostAuthFileEntry, settings rolling.Settings, now time.Time) []pluginapi.HostAuthFileEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	present := make(map[string]bool, len(accounts))
	var due []pluginapi.HostAuthFileEntry
	for _, account := range accounts {
		present[account.ID] = true
		if !settings.ShouldRoll(account.ID, account.Disabled) {
			continue
		}
		state := r.stateLocked(account.ID)
		if state.Pinging || now.Before(state.NextPingAt) {
			continue
		}
		// The host holds the account in a cooldown: a ping would only add a failure.
		// Checked from the live list every round and never written into NextPingAt.
		if _, cooling := rolling.HostCooldownWait(account.NextRetryAfter, now); cooling {
			continue
		}
		// Known used-up weekly limit (for example from a seeded or older schedule):
		// wait for the weekly reset instead of sending a ping that cannot succeed.
		if weekly, ok := rolling.WeeklyWait(state.Limits, now); ok {
			state.NextPingAt = weekly
			state.Mode = rolling.ModeWeeklyReached
			r.saveStateLocked()
			continue
		}
		state.Pinging = true
		due = append(due, account)
	}
	// An empty list right after start usually means the host has not loaded auths yet,
	// so keep the schedule instead of forgetting every account.
	if len(accounts) > 0 {
		for id := range r.states {
			if !present[id] {
				delete(r.states, id)
			}
		}
	}
	return due
}

// claim marks one account as pinging for a manual ping. It fails if a ping is already running.
func (r *roller) claim(accountID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	state := r.stateLocked(accountID)
	if state.Pinging {
		return false
	}
	state.Pinging = true
	return true
}

func (r *roller) release(accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stateLocked(accountID).Pinging = false
}

func (r *roller) snapshot(accountID string) (accountState, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	state, ok := r.states[accountID]
	if !ok {
		return accountState{}, false
	}
	return *state, true
}

func (r *roller) stateLocked(accountID string) *accountState {
	state, ok := r.states[accountID]
	if !ok {
		state = &accountState{}
		r.states[accountID] = state
	}
	return state
}

// ping sends one message through the exact account and records when to ping it next.
// The caller must have claimed the account.
func (r *roller) ping(account pluginapi.HostAuthFileEntry, settings rolling.Settings, manual bool) {
	at := time.Now()
	model := settings.PickModel(rand.IntN)
	limits, status, err := sendPing(account.ID, model, settings.Prompt)
	outcome := rolling.Outcome{At: at, OK: err == nil, Limits: limits, Manual: manual}
	if err != nil {
		outcome.CooldownUntil = cooldownUntil(account.ID)
		outcome.Failure = rolling.ParseFailure(status, failureText(err))
	}

	r.mu.Lock()
	state := r.stateLocked(account.ID)
	outcome.Scheduled = state.NextPingAt
	outcome.Mode = state.Mode
	outcome.Known = state.Limits
	if err != nil {
		outcome.Failures = state.Failures + 1
	}
	next := rolling.NextPing(outcome)
	state.Pinging = false
	state.LastPingAt = at
	state.LastOK = err == nil
	state.LastStatus = status
	state.LastError = ""
	state.LastModel = model
	if err != nil {
		state.LastError = err.Error()
		state.Failures = outcome.Failures
		state.Wait = outcome.Failure.Wait
		// A 429 means the account's own traffic hit a limit; the host cooldown says which.
		if state.Wait == rolling.WaitQuotaExhausted {
			if learned, ok := rolling.LearnFromCooldown(state.Limits, at, outcome.CooldownUntil); ok {
				state.Limits = learned
			}
		}
		if _, waiting := rolling.WeeklyWait(state.Limits, at); waiting {
			state.Mode = rolling.ModeWeeklyReached
		}
	} else {
		state.Limits = limits
		state.Mode = limits.Mode()
		state.Failures = 0
		state.Wait = rolling.WaitNone
	}
	state.NextPingAt = next
	r.saveStateLocked()
	r.mu.Unlock()

	fields := map[string]any{"account": accountName(account), "model": model, "next_ping": next.Format(time.RFC3339)}
	if account.Disabled {
		fields["cpa_disabled"] = true
	}
	if err != nil {
		fields["error"] = err.Error()
		fields["failures"] = outcome.Failures
		if outcome.Failure.Wait != rolling.WaitNone {
			fields["wait"] = string(outcome.Failure.Wait)
		}
		hostLog("warn", "Claude keep-rolling ping failed", fields)
		return
	}
	fields["mode"] = string(limits.Mode())
	if !limits.FiveHourReset.IsZero() {
		fields["window_reset"] = limits.FiveHourReset.Format(time.RFC3339)
	}
	if !limits.WeeklyReset.IsZero() {
		fields["weekly_reset"] = limits.WeeklyReset.Format(time.RFC3339)
	}
	hostLog("info", "Claude keep-rolling ping sent", fields)
}

// cooldownUntil returns the retry time the host recorded for the account after a failure,
// which for a rate limit is the window reset parsed from the rejected response.
func cooldownUntil(accountID string) time.Time {
	accounts, err := listClaudeAccounts()
	if err != nil {
		return time.Time{}
	}
	for _, account := range accounts {
		if account.ID == accountID {
			return account.NextRetryAfter
		}
	}
	return time.Time{}
}

type claudeMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type claudeRequest struct {
	Model     string          `json:"model"`
	MaxTokens int             `json:"max_tokens"`
	Messages  []claudeMessage `json:"messages"`
}

// sendPing returns the rate limits from a successful reply and the HTTP status.
// The host returns a failed reply as an error without its headers. No tools are declared,
// so the model can only answer with text. No host callback ID is passed, so a
// manual ping is not cancelled when its browser request goes away.
func sendPing(accountID, model, prompt string) (rolling.Limits, int, error) {
	body, err := json.Marshal(claudeRequest{
		Model:     model,
		MaxTokens: pingMaxTokens,
		Messages:  []claudeMessage{{Role: "user", Content: prompt}},
	})
	if err != nil {
		return rolling.Limits{}, 0, err
	}
	raw, err := callHost(pluginabi.MethodHostModelExecute, pluginapi.HostModelExecutionRequest{
		EntryProtocol:  "claude",
		ExitProtocol:   "claude",
		Model:          model,
		Body:           body,
		ForcedProvider: "claude",
		AuthID:         accountID,
	})
	if err != nil {
		var hostErr *hostError
		if errors.As(err, &hostErr) {
			return rolling.Limits{}, hostErr.Status, err
		}
		return rolling.Limits{}, 0, err
	}
	var resp pluginapi.HostModelExecutionResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return rolling.Limits{}, 0, fmt.Errorf("decode model response: %w", err)
	}
	if resp.StatusCode >= 400 {
		return rolling.Limits{}, resp.StatusCode, &replyError{status: resp.StatusCode, body: string(resp.Body)}
	}
	return rolling.ParseLimits(resp.Headers), resp.StatusCode, nil
}

type authListResponse struct {
	Files []pluginapi.HostAuthFileEntry `json:"files"`
}

// listClaudeAccounts returns Claude OAuth accounts sorted by display name.
func listClaudeAccounts() ([]pluginapi.HostAuthFileEntry, error) {
	raw, err := callHost(pluginabi.MethodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var list authListResponse
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("decode auth list: %w", err)
	}
	accounts := make([]pluginapi.HostAuthFileEntry, 0, len(list.Files))
	for _, file := range list.Files {
		if strings.TrimSpace(file.ID) == "" || !isClaudeOAuth(file) {
			continue
		}
		accounts = append(accounts, file)
	}
	sort.Slice(accounts, func(i, j int) bool {
		return strings.ToLower(accountName(accounts[i])) < strings.ToLower(accountName(accounts[j]))
	})
	return accounts, nil
}

// isClaudeOAuth excludes Claude API-key credentials, which bill per request and have no usage window.
func isClaudeOAuth(file pluginapi.HostAuthFileEntry) bool {
	claude := strings.EqualFold(strings.TrimSpace(file.Provider), "claude") || strings.EqualFold(strings.TrimSpace(file.Type), "claude")
	accountType := strings.TrimSpace(file.AccountType)
	return claude && (accountType == "" || strings.EqualFold(accountType, "oauth"))
}

func accountName(account pluginapi.HostAuthFileEntry) string {
	for _, name := range []string{account.Email, account.Label, account.Name, account.ID} {
		if strings.TrimSpace(name) != "" {
			return name
		}
	}
	return ""
}

func hostLog(level, message string, fields map[string]any) {
	fields["plugin"] = pluginID
	_, _ = callHost(pluginabi.MethodHostLog, map[string]any{"level": level, "message": message, "fields": fields})
}

// replyError is an error reply from upstream. Error() keeps the saved text short, while
// failureText hands the whole body to rolling.ParseFailure.
type replyError struct {
	status int
	body   string
}

func (e *replyError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.status, truncate(e.body, 300))
}

func failureText(err error) string {
	var reply *replyError
	if errors.As(err, &reply) {
		return reply.body
	}
	return err.Error()
}

func truncate(value string, limit int) string {
	value = strings.TrimSpace(value)
	if len(value) <= limit {
		return value
	}
	for limit > 0 && !utf8.RuneStart(value[limit]) {
		limit--
	}
	return value[:limit] + "..."
}

// stateFile returns where the schedule is persisted: the host's plugins directory next to
// its config file when present, otherwise the config file's directory.
func (r *roller) stateFile() string {
	if r.statePath != "" {
		return r.statePath
	}
	workDir, _ := os.Getwd()
	dir := filepath.Dir(rolling.HostConfigPath(os.Args, workDir))
	if info, err := os.Stat(filepath.Join(dir, "plugins")); err == nil && info.IsDir() {
		dir = filepath.Join(dir, "plugins")
	}
	return filepath.Join(dir, stateFileName)
}

// loadStateLocked reads the persisted schedule once per process. A missing or unreadable
// file starts empty, which pings every account once, as before.
func (r *roller) loadStateLocked() {
	if r.loaded {
		return
	}
	r.loaded = true
	raw, err := os.ReadFile(r.stateFile())
	if err != nil {
		return
	}
	var saved map[string]*accountState
	if err := json.Unmarshal(raw, &saved); err != nil {
		return
	}
	changed := false
	for id, state := range saved {
		if state == nil || r.states[id] != nil {
			continue
		}
		state.Pinging = false
		if upgradeRateLimitState(state) {
			changed = true
		}
		// Show a known used-up weekly limit as waiting for its reset right away.
		if weekly, ok := rolling.WeeklyWait(state.Limits, time.Now()); ok && state.NextPingAt.Before(weekly) {
			state.NextPingAt = weekly
			state.Mode = rolling.ModeWeeklyReached
			changed = true
		}
		r.states[id] = state
	}
	if changed {
		r.saveStateLocked()
	}
}

// upgradeRateLimitState marks a 429 saved by an older version as a quota wait. Its
// next ping was set from the host cooldown, so one more than a five-hour window ahead
// is the weekly reset the account waits for.
func upgradeRateLimitState(state *accountState) bool {
	if state.LastOK || state.LastStatus != 429 || state.Wait != rolling.WaitNone {
		return false
	}
	if rolling.ParseFailure(state.LastStatus, state.LastError).Wait != rolling.WaitQuotaExhausted {
		return false
	}
	state.Wait = rolling.WaitQuotaExhausted
	if state.NextPingAt.Sub(state.LastPingAt) > 6*time.Hour {
		if learned, ok := rolling.LearnFromCooldown(state.Limits, state.LastPingAt, state.NextPingAt.Add(-rolling.ResetBuffer)); ok {
			state.Limits = learned
			if learned.WeeklyReached() {
				state.Mode = rolling.ModeWeeklyReached
			}
		}
	}
	return true
}

// saveStateLocked writes the schedule atomically. Failures are logged and otherwise ignored.
func (r *roller) saveStateLocked() {
	raw, err := json.MarshalIndent(r.states, "", "  ")
	if err != nil {
		return
	}
	path := r.stateFile()
	tmp := path + ".tmp"
	if err = os.WriteFile(tmp, raw, 0o600); err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		go hostLog("warn", "saving the keep-rolling schedule failed", map[string]any{"path": path, "error": err.Error()})
	}
}
