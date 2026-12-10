// Package quota classifies provider failures and maintains a locked quota ledger.
package quota

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrorClass categorizes a provider execution failure for retry, cooldown, and failover decisions.
type ErrorClass string

const (
	// QuotaExhausted indicates the provider's usage or spending limit has been reached.
	QuotaExhausted ErrorClass = "quota_exhausted"
	// RateLimited indicates transient throttling such as HTTP 429 or retry-after responses.
	RateLimited ErrorClass = "rate_limited"
	// AuthOrBinaryError indicates authentication failure, missing credentials, or an unexecutable binary.
	AuthOrBinaryError ErrorClass = "auth_or_binary_error"
	// ContractError indicates an invalid request, schema, or unsupported model error.
	ContractError ErrorClass = "contract_error"
	// TransientExecError indicates an unclassified execution failure that may succeed on retry.
	TransientExecError ErrorClass = "transient_exec_error"
	// AdapterError marks malformed, empty or unparseable provider output and
	// rejected adapter arguments. Unlike ContractError, which is reserved for
	// invalid user requests, it cools down the provider and permits failover.
	AdapterError ErrorClass = "adapter_error"
)

const maxCooldown = 24 * time.Hour

const diagnosticLimit = 2048

// DiagnosticTail bounds the raw diagnostics used to classify execution failures.
func DiagnosticTail(message string) string {
	if len(message) > diagnosticLimit {
		return message[len(message)-diagnosticLimit:]
	}
	return message
}

var (
	quotaPattern    = regexp.MustCompile(`(?i)\b(?:insufficient_quota|usage limit|hit your limit|limit reached|out of (?:extra )?usage|(?:5-hour|weekly|daily|session) limit|reached your (?:\S+\s+){0,3}limit|quota (?:exceeded|exhausted)|credit balance|resource_exhausted|spending limit)\b`)
	ratePattern     = regexp.MustCompile(`(?i)\b(?:HTTP(?:[ /]\S*)?\s+429|too many requests|rate[ _]limit(?:ed|ing)?|retry[-_ ]after)\b`)
	authPattern     = regexp.MustCompile(`(?i)\b(?:HTTP(?:[ /]\S*)?\s+(?:401|403)|unauthorized|unauthenticated|authentication|authenticate|oauth session expired|invalid api key|invalid_api_key|permission denied|not logged in|executable file not found)\b`)
	adapterPattern  = regexp.MustCompile(`(?i)\b(?:unknown (?:flag|option)|unexpected argument|unrecognized (?:flag|option|argument)|flag provided but not defined|flag needs an argument)\b`)
	contractPattern = regexp.MustCompile(`(?i)\b(?:schema|invalid model|unsupported model|contract|invalid_request)\b`)
)

// Classify maps a provider failure's diagnostic output and exit code to an ErrorClass.
func Classify(message string, code int) ErrorClass {
	message = DiagnosticTail(message)
	switch {
	case quotaPattern.MatchString(message):
		return QuotaExhausted
	case ratePattern.MatchString(message):
		return RateLimited
	case code == 126 || code == 127, authPattern.MatchString(message):
		return AuthOrBinaryError
	case adapterPattern.MatchString(message):
		return AdapterError
	case contractPattern.MatchString(message):
		return ContractError
	default:
		return TransientExecError
	}
}

var (
	retryPattern = regexp.MustCompile(`(?i)retry[-_ ]after["\s:=]+([0-9]+(?:\.[0-9]+)?)`)
	clockPattern = regexp.MustCompile(`(?i)resets?\s+(?:at\s+)?(\d{1,2})(?::(\d{2}))?\s*(am|pm)\b(?:\s*\(([^)]+)\))?`)
	stampPattern = regexp.MustCompile(`(?i)\b(?:resets?|retry|until)\S*\s+(?:at\s+)?(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2}))`)
)

// ParseReset interprets wall-clock times in now's location unless a timezone is
// supplied in parentheses. An already elapsed clock time means the next day.
func ParseReset(message string, now time.Time) (time.Time, bool) {
	if match := retryPattern.FindStringSubmatch(message); match != nil {
		seconds, err := strconv.ParseFloat(match[1], 64)
		if err == nil && seconds >= 0 && seconds <= maxCooldown.Seconds() {
			return now.Add(time.Duration(seconds * float64(time.Second))), true
		}
		if err == nil && seconds > maxCooldown.Seconds() {
			return now.Add(maxCooldown), true
		}
	}
	for _, match := range stampPattern.FindAllStringSubmatch(message, -1) {
		if reset, err := time.Parse(time.RFC3339Nano, strings.ToUpper(match[1])); err == nil {
			return boundReset(reset, now), true
		}
	}
	match := clockPattern.FindStringSubmatch(message)
	if match == nil {
		return time.Time{}, false
	}
	hour, err := strconv.Atoi(match[1])
	if err != nil {
		return time.Time{}, false
	}
	minute := 0
	if match[2] != "" {
		minute, err = strconv.Atoi(match[2])
		if err != nil {
			return time.Time{}, false
		}
	}
	if hour < 1 || hour > 12 || minute > 59 {
		return time.Time{}, false
	}
	location := now.Location()
	if match[4] != "" {
		location, err = time.LoadLocation(match[4])
		if err != nil {
			return time.Time{}, false
		}
	}
	hour %= 12
	if strings.EqualFold(match[3], "pm") {
		hour += 12
	}
	local := now.In(location)
	reset := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, location)
	if !reset.After(now) {
		reset = reset.AddDate(0, 0, 1)
	}
	return boundReset(reset, now), true
}

func boundReset(reset, now time.Time) time.Time {
	latest := now.Add(maxCooldown)
	if reset.After(latest) {
		return latest
	}
	return reset
}
