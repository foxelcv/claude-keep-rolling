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
