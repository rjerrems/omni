package telemetry

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rjerrems/omni/internal/paths"
)

const keyLen = 32

// Closed error_code enum.
const (
	CodeHTTP429                = "http_429"
	CodeHTTP401403             = "http_401_403"
	CodeQuotaExhausted         = "quota_exhausted"
	CodeBinaryMissing          = "binary_missing"
	CodeTimeoutPhase           = "timeout_phase"
	CodeTimeoutOverall         = "timeout_overall"
	CodeCancelled              = "cancelled"
	CodeJSONEnvelopeInvalid    = "json_envelope_invalid"
	CodeSchemaInvalid          = "schema_invalid"
	CodeReviewContradiction    = "review_contradiction"
	CodeDegradedEmpty          = "degraded_empty"
	CodeDegradedGreeting       = "degraded_greeting"
	CodeCriticMutation         = "critic_mutation"
	CodeProtectedPathViolation = "protected_path_violation"
	CodeRollbackFailed         = "rollback_failed"
	CodeOther                  = "other"

	CodeMaxRounds          = "max_rounds"
	CodeVerifyFailed       = "verify_failed"
	CodeUnresolvedFindings = "unresolved_findings"
	CodeProviderError      = "provider_error"
	CodeMaxTokens          = "max_tokens"
	CodeNoOrthogonal       = "no_orthogonal_provider"
	CodeTransientExecError = "transient_exec_error"
	CodeRateLimited        = "rate_limited"
	CodeAdapterError       = "adapter_error"
	CodeAuthOrBinaryError  = "auth_or_binary_error"
	CodeContractError      = "contract_error"
	CodeInvalidRequest     = "invalid_request"
	CodeProviderKilled     = "provider_killed"
)

var errorCodes = map[string]bool{
	CodeHTTP429: true, CodeHTTP401403: true, CodeQuotaExhausted: true, CodeBinaryMissing: true,
	CodeTimeoutPhase: true, CodeTimeoutOverall: true, CodeCancelled: true, CodeJSONEnvelopeInvalid: true,
	CodeSchemaInvalid: true, CodeReviewContradiction: true, CodeDegradedEmpty: true, CodeDegradedGreeting: true,
	CodeCriticMutation: true, CodeProtectedPathViolation: true, CodeRollbackFailed: true, CodeOther: true,
	CodeMaxRounds: true, CodeVerifyFailed: true, CodeUnresolvedFindings: true, CodeProviderError: true,
	CodeMaxTokens: true, CodeNoOrthogonal: true, CodeTransientExecError: true, CodeRateLimited: true,
	CodeAdapterError: true, CodeAuthOrBinaryError: true, CodeContractError: true, CodeInvalidRequest: true,
	CodeProviderKilled: true,
}

// IsValidHumanOutcome reports whether outcome is in the closed set.
func IsValidHumanOutcome(outcome string) bool {
	return HumanOutcomeDimension(outcome) != ""
}

// HumanOutcomeDimension returns the dimension of an allowed outcome, or "".
func HumanOutcomeDimension(outcome string) string {
	switch outcome {
	case "shipped", "reverted":
		return "disposition"
	case "checked_clean", "silent_bug":
		return "correctness"
	case "critic_ok", "critic_noise":
		return "critic_quality"
	default:
		return ""
	}
}

var (
	identRe = regexp.MustCompile(`^[a-zA-Z0-9._:/@-]{1,64}$`)
	slugRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

	keyMu     sync.Mutex
	cachedKey []byte
	cachedFor string
	haveKey   bool
)

// keyPath returns the key file location, or "" when an ephemeral key is appropriate.
func keyPath() string {
	return resolveKeyPath(testing.Testing())
}

func resolveKeyPath(isTest bool) string {
	if disabled() {
		return ""
	}
	if p := os.Getenv("OMNI_TELEMETRY_KEY_PATH"); p != "" {
		return p
	}
	if p := os.Getenv("OMNI_TELEMETRY_PATH"); p != "" {
		return filepath.Join(filepath.Dir(p), "telemetry.key")
	}
	if isTest {
		return ""
	}
	if legacyDir := legacyTelemetryDir(); legacyDir != "" {
		return filepath.Join(filepath.Dir(legacyDir), "telemetry.key")
	}
	stateDir, err := paths.StateDir()
	if err != nil || stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, "telemetry", "telemetry.key")
}

func randomKey() []byte {
	k := make([]byte, keyLen)
	if _, err := rand.Read(k); err != nil {
		panic(fmt.Sprintf("telemetry: random key: %v", err))
	}
	return k
}

// readKey reads an existing key file, requiring a regular file of keyLen bytes
// and tightening any broader permissions to 0600.
func readKey(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("telemetry key %s is not a regular file", path)
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(path, 0o600); err != nil {
			return nil, fmt.Errorf("restrict telemetry key permissions: %w", err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(data) != keyLen {
		return nil, fmt.Errorf("telemetry key %s has invalid length %d", path, len(data))
	}
	return data, nil
}

func loadOrCreateKey(path string) ([]byte, error) {
	if data, err := readKey(path); err == nil {
		return data, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".telemetry.key.*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	key := randomKey()
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(key)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	// Link fails if another process won the race; then read its key.
	if err = os.Link(tmp.Name(), path); err != nil {
		if errors.Is(err, os.ErrExist) {
			return readKey(path)
		}
		return nil, err
	}
	return key, nil
}

// getKey returns the active HMAC key. On any failure it falls back to an
// ephemeral in-memory key so telemetry never exposes unkeyed hashes.
func getKey() []byte {
	path := keyPath()
	keyMu.Lock()
	defer keyMu.Unlock()
	if haveKey && cachedFor == path {
		return cachedKey
	}
	var key []byte
	if path != "" {
		if k, err := loadOrCreateKey(path); err == nil {
			key = k
		}
	}
	if key == nil {
		key = randomKey()
	}
	cachedKey, cachedFor, haveKey = key, path, true
	return key
}

// KeyID returns an 8-hex SHA-256 prefix identifying the active key.
func KeyID() string {
	sum := sha256.Sum256(getKey())
	return hex.EncodeToString(sum[:])[:8]
}

func mac(domain, value string) string {
	h := hmac.New(sha256.New, getKey())
	h.Write([]byte(domain))
	h.Write([]byte{0})
	h.Write([]byte(value))
	return hex.EncodeToString(h.Sum(nil))
}

// Fingerprint returns a 32-hex domain-separated HMAC of value; "" maps to "".
func Fingerprint(domain, value string) string {
	if value == "" {
		return ""
	}
	return mac("fp:"+domain, value)[:32]
}

// FindingFingerprint returns a 12-hex HMAC identifying a review finding.
func FindingFingerprint(cleanFile, category, normalizedTitle string) string {
	return mac("finding", cleanFile+"\x00"+category+"\x00"+normalizedTitle)[:12]
}

var tagRes = map[string]*regexp.Regexp{
	"enum":    regexp.MustCompile(`^[a-z0-9_]{1,48}$`),
	"hex":     regexp.MustCompile(`^[0-9a-f]{1,64}$`),
	"version": regexp.MustCompile(`^[A-Za-z0-9._+-]{1,32}$`),
	"slug":    slugRe,
	"arm":     regexp.MustCompile(`^[a-z0-9][a-z0-9._:/-]{0,95}$`),
}

// validate walks v and rejects any non-empty string that does not match the
// shape named by its telemetry tag, so free-form or sensitive text never
// reaches the event file. The error names the field, never the value.
func validate(v reflect.Value, path string) error {
	switch v.Kind() {
	case reflect.Ptr:
		if v.IsNil() {
			return nil
		}
		return validate(v.Elem(), path)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			if err := validate(v.Index(i), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Struct:
		t := v.Type()
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			p := path + "." + f.Name
			fv := v.Field(i)
			if fv.Kind() == reflect.String {
				if err := validateString(fv.String(), f.Tag.Get("telemetry"), p); err != nil {
					return err
				}
				continue
			}
			if fv.Kind() == reflect.Slice && fv.Type().Elem().Kind() == reflect.String {
				tag := f.Tag.Get("telemetry")
				for j := 0; j < fv.Len(); j++ {
					if err := validateString(fv.Index(j).String(), tag, fmt.Sprintf("%s[%d]", p, j)); err != nil {
						return err
					}
				}
				continue
			}
			if err := validate(fv, p); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateString(s, tag, path string) error {
	if tag == "human_outcome" {
		if !IsValidHumanOutcome(s) {
			return fmt.Errorf("%s: invalid human outcome", path)
		}
		return nil
	}
	if s == "" {
		return nil
	}
	if tag == "rfc3339" {
		if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
			return fmt.Errorf("%s: invalid rfc3339 value", path)
		}
		return nil
	}
	re, ok := tagRes[tag]
	if !ok || !re.MatchString(s) {
		return fmt.Errorf("%s: value does not match %q shape", path, tag)
	}
	return nil
}

// SanitizeIdentifier passes through safe identifiers and masks everything else.
func SanitizeIdentifier(v string) string {
	if v == "" {
		return ""
	}
	if identRe.MatchString(v) {
		return v
	}
	return "invalid_identifier"
}

// SanitizeProgramName reduces a command to a validated basename slug.
func SanitizeProgramName(cmd string) string {
	base := filepath.Base(strings.TrimSpace(cmd))
	if slugRe.MatchString(base) {
		return base
	}
	return "other"
}

// NormalizeErrorCode maps free-form failure details onto the closed enum.
func NormalizeErrorCode(errMsg string, errorClass string, rawCode int, timedOut bool, stopReason string) string {
	class := strings.ToLower(errorClass)
	stop := strings.ToLower(stopReason)
	text := strings.ToLower(errMsg + " " + class + " " + stop)
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(text, s) {
				return true
			}
		}
		return false
	}
	// Cleanup failures are never masked by cancellation, timeout, or class.
	switch {
	case has("protected path", "protected_path"):
		return CodeProtectedPathViolation
	case has("rollback"):
		return CodeRollbackFailed
	case has("critic mutation", "critic_mutation", "critic modified"):
		return CodeCriticMutation
	}
	if errorCodes[class] {
		return class
	}
	if errorCodes[stop] {
		return stop
	}
	switch {
	case timedOut || has("timeout", "timed out", "deadline exceeded"):
		if has("overall", "total") {
			return CodeTimeoutOverall
		}
		return CodeTimeoutPhase
	case has("cancel"):
		return CodeCancelled
	case rawCode == 137 || rawCode == 143:
		return CodeProviderKilled
	case rawCode == 429 || has("429", "rate limit", "too many requests"):
		return CodeHTTP429
	case has("quota", "exhausted", "resource_exhausted"):
		return CodeQuotaExhausted
	case rawCode == 401 || rawCode == 403 || has("401", "403", "unauthorized", "forbidden"):
		return CodeHTTP401403
	case has("executable file not found", "binary not found", "no such file or directory", "binary_missing"):
		return CodeBinaryMissing
	case has("contradict"):
		return CodeReviewContradiction
	case has("greeting"):
		return CodeDegradedGreeting
	case has("empty output", "degraded_empty", "empty response"):
		return CodeDegradedEmpty
	case has("envelope"):
		return CodeJSONEnvelopeInvalid
	case has("schema"):
		return CodeSchemaInvalid
	}
	return CodeOther
}
