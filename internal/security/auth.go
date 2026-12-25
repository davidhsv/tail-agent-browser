package security

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	defaultTokenBytes   = 32
	defaultMaxFailures  = 10
	defaultFailWindow   = 10 * time.Minute
	defaultLockDuration = 10 * time.Minute
)

// AuthOption configures an Authenticator.
type AuthOption func(*Authenticator)

// WithClock overrides the time source used for lockout tracking (intended for tests).
func WithClock(clock func() time.Time) AuthOption {
	return func(a *Authenticator) {
		if clock != nil {
			a.clock = clock
		}
	}
}

// WithLockout configures the sliding-window brute-force lockout parameters.
func WithLockout(maxFailures int, window, lockDuration time.Duration) AuthOption {
	return func(a *Authenticator) {
		a.maxFailures = maxFailures
		a.window = window
		a.lockDuration = lockDuration
	}
}

// Authenticator enforces Bearer token authentication with brute-force lockout protection.
type Authenticator struct {
	token      string
	tokenBytes []byte

	clock        func() time.Time
	maxFailures  int
	window       time.Duration
	lockDuration time.Duration

	mu          sync.Mutex
	failures    []time.Time
	lockedUntil time.Time
}

// NewRandomAuthenticator creates an Authenticator with a fresh 256-bit cryptographically
// random hex token (64 hex characters).
func NewRandomAuthenticator(opts ...AuthOption) (*Authenticator, error) {
	var raw [defaultTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, fmt.Errorf("generate auth token: %w", err)
	}
	return NewAuthenticator(hex.EncodeToString(raw[:]), opts...)
}

// NewAuthenticator creates an Authenticator using the provided Bearer token and options.
func NewAuthenticator(token string, opts ...AuthOption) (*Authenticator, error) {
	if token == "" || strings.TrimSpace(token) != token || strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("auth token must be non-empty and contain no whitespace")
	}

	a := &Authenticator{
		token:        token,
		tokenBytes:   []byte(token),
		clock:        time.Now,
		maxFailures:  defaultMaxFailures,
		window:       defaultFailWindow,
		lockDuration: defaultLockDuration,
	}

	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}

	if a.maxFailures <= 0 {
		return nil, fmt.Errorf("invalid lockout maxFailures %d: must be positive", a.maxFailures)
	}
	if a.window <= 0 {
		return nil, fmt.Errorf("invalid lockout window %s: must be positive", a.window)
	}
	if a.lockDuration <= 0 {
		return nil, fmt.Errorf("invalid lockout duration %s: must be positive", a.lockDuration)
	}

	return a, nil
}

// Token returns the configured Bearer token.
func (a *Authenticator) Token() string {
	return a.token
}

// Middleware wraps next with Bearer token verification and sliding-window brute-force lockout.
func (a *Authenticator) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		now := a.clock()

		if a.isLocked(now) {
			writeJSONError(w, http.StatusTooManyRequests, `{"error":"too many failed authentication attempts"}`)
			return
		}

		provided, ok := parseBearerToken(r.Header.Get("Authorization"))
		if !ok || subtle.ConstantTimeCompare([]byte(provided), a.tokenBytes) != 1 {
			a.recordFailure(now)
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeJSONError(w, http.StatusUnauthorized, `{"error":"unauthorized"}`)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (a *Authenticator) isLocked(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return now.Before(a.lockedUntil)
}

func (a *Authenticator) recordFailure(now time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()

	if now.Before(a.lockedUntil) {
		return
	}

	cutoff := now.Add(-a.window)
	pruned := a.failures[:0]
	for _, ts := range a.failures {
		if ts.After(cutoff) {
			pruned = append(pruned, ts)
		}
	}
	pruned = append(pruned, now)
	a.failures = pruned

	if len(a.failures) >= a.maxFailures {
		a.lockedUntil = now.Add(a.lockDuration)
		a.failures = nil
	}
}

func parseBearerToken(header string) (string, bool) {
	scheme, creds, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || creds == "" {
		return "", false
	}
	return creds, true
}

func writeJSONError(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
