package rolling

import (
	"encoding/json"
	"strings"
	"time"
)

// Wait names what a failed account waits for, as shown on the status page.
type Wait string

const (
	// WaitNone: an ordinary failure, retried with FailureBackoff.
	WaitNone Wait = ""
	// WaitModelCooldown: CLIProxyAPI rejected the ping locally because every credential
	// for the model is cooling down; the reply says how long.
	WaitModelCooldown Wait = "model_cooldown"
	// WaitOrgOAuthDenied: Anthropic refuses OAuth for the account's organization. It is
	// not a rate limit, so pinging sooner than MaxFailureBackoff only adds failures.
	WaitOrgOAuthDenied Wait = "org_oauth_denied"
	// WaitQuotaExhausted: Anthropic answered 429 rate_limit_error. The account's own
	// traffic used up a limit the plugin never saw (only its own successful pings carry
	// headers), so it waits for the reset CLIProxyAPI reports instead of a broken account.
	WaitQuotaExhausted Wait = "quota_exhausted"
)

// Failure is what a failed ping's error says about when trying again can help.
type Failure struct {
	Wait Wait
	// ResetIn is the cooldown left, for WaitModelCooldown.
	ResetIn time.Duration
}

// ParseFailure reads a failed ping's HTTP status and error text. The host passes the
// rejected body through as the error message, after an "HTTP <status>: " prefix.
func ParseFailure(status int, message string) Failure {
	body := message
	if i := strings.Index(body, "{"); i >= 0 {
		body = body[i:]
	}
	var reply struct {
		Error struct {
			Type         string `json:"type"`
			Code         string `json:"code"`
			Message      string `json:"message"`
			ResetSeconds int64  `json:"reset_seconds"`
			Details      struct {
				ErrorCode string `json:"error_code"`
			} `json:"details"`
		} `json:"error"`
	}
	_ = json.Unmarshal([]byte(body), &reply)
	if reply.Error.Code == "model_cooldown" && reply.Error.ResetSeconds > 0 {
		return Failure{Wait: WaitModelCooldown, ResetIn: time.Duration(reply.Error.ResetSeconds) * time.Second}
	}
	if status == 429 && (reply.Error.Type == "rate_limit_error" || strings.Contains(message, "rate_limit_error")) {
		return Failure{Wait: WaitQuotaExhausted}
	}
	if status == 403 {
		code := strings.ToLower(reply.Error.Details.ErrorCode)
		text := strings.ToLower(reply.Error.Message + " " + message)
		if strings.HasPrefix(code, "oauth_not_allowed") || strings.Contains(text, "oauth authentication is currently not allowed") {
			return Failure{Wait: WaitOrgOAuthDenied}
		}
	}
	return Failure{}
}

// HostCooldownWait reports whether the host still holds the account in an account-level
// cooldown. It is read again every round from the live account list and never stored,
// so the host lifting or extending a cooldown takes effect on the next round.
func HostCooldownWait(nextRetryAfter, now time.Time) (time.Time, bool) {
	if nextRetryAfter.IsZero() {
		return time.Time{}, false
	}
	until := nextRetryAfter.Add(ResetBuffer)
	if !until.After(now) || until.Sub(now) > weeklyMaxAhead {
		return time.Time{}, false
	}
	return until, true
}

// minLearnedCooldown keeps a short host backoff from being read as a limit reset.
const minLearnedCooldown = 30 * time.Minute

// LearnFromCooldown folds what a rate-limited ping reveals into the known limits.
// Failed replies reach plugins without headers, but CLIProxyAPI cools the account
// down until the limit it hit resets: up to a five-hour window ahead means the
// five-hour limit, further ahead (within a week) the weekly limit. It returns false
// when the cooldown says nothing about a reset.
func LearnFromCooldown(known Limits, at, cooldown time.Time) (Limits, bool) {
	if cooldown.IsZero() || !cooldown.After(at) {
		return known, false
	}
	ahead := cooldown.Sub(at)
	switch {
	case ahead < minLearnedCooldown:
		return known, false
	case ahead <= fiveHourMaxAhead:
		known.FiveHour = true
		known.FiveHourReset = cooldown
	case ahead <= weeklyMaxAhead:
		known.Weekly = true
		known.WeeklyRejected = true
		known.WeeklyReset = cooldown
	default:
		return known, false
	}
	return known, true
}
