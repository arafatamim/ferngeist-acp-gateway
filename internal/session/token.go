package session

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// attachClaim represents a single-use token for session reconnection.
type attachClaim struct {
	SessionID string
	DeviceID  string
	ExpiresAt time.Time
}

// maxAttachTokens hard-bounds the map under a mint flood between two sweeps.
// Overflow evicts the soonest-expiring entry first.
const maxAttachTokens = 4096

// TokenService mints and validates single-use attach tokens for session
// reconnection.
type TokenService struct {
	logger       *slog.Logger
	mu           sync.Mutex
	now          func() time.Time
	attachTokens map[string]attachClaim
}

// NewTokenService creates a new attach token service.
func NewTokenService(logger *slog.Logger) *TokenService {
	return &TokenService{
		logger:       logger.With("component", "token"),
		now:          time.Now,
		attachTokens: make(map[string]attachClaim),
	}
}

// Mint creates a single-use attach token bound to a session and device.
// Returns an error if the random source fails (extremely unlikely).
func (s *TokenService) Mint(sessionID, deviceID string, ttl time.Duration) (string, error) {
	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return "", fmt.Errorf("generate attach token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	if len(s.attachTokens) >= maxAttachTokens {
		// Fresh flood: sweep first, then evict the soonest-expiring entry
		// so the map stays bounded without refusing new mints.
		s.sweepLocked(now)
		if len(s.attachTokens) >= maxAttachTokens {
			s.evictOldestLocked()
		}
	}
	s.attachTokens[token] = attachClaim{
		SessionID: sessionID,
		DeviceID:  deviceID,
		ExpiresAt: now.Add(ttl),
	}
	return token, nil
}

// Validate verifies and consumes a single-use attach token.
func (s *TokenService) Validate(token string) (sessionID, deviceID string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	claim, ok := s.attachTokens[token]
	if !ok {
		return "", "", ErrAttachTokenInvalid
	}
	if s.now().UTC().After(claim.ExpiresAt) {
		delete(s.attachTokens, token)
		return "", "", ErrAttachTokenExpired
	}
	delete(s.attachTokens, token) // consume single-use
	return claim.SessionID, claim.DeviceID, nil
}

// Sweep deletes every token past its TTL. The daemon calls it periodically.
func (s *TokenService) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sweepLocked(s.now().UTC())
}

// sweepLocked deletes every token past its TTL. Caller holds s.mu.
func (s *TokenService) sweepLocked(now time.Time) {
	for token, claim := range s.attachTokens {
		if now.After(claim.ExpiresAt) {
			delete(s.attachTokens, token)
		}
	}
}

// evictOldestLocked removes the soonest-expiring token to hold the cap under
// a fresh-token flood. Caller holds s.mu.
func (s *TokenService) evictOldestLocked() {
	oldest := ""
	var oldestExp time.Time
	first := true
	for token, claim := range s.attachTokens {
		if first || claim.ExpiresAt.Before(oldestExp) {
			oldest, oldestExp, first = token, claim.ExpiresAt, false
		}
	}
	if !first {
		delete(s.attachTokens, oldest)
	}
}

// ClearAll removes all in-memory attach tokens.
func (s *TokenService) ClearAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.attachTokens = make(map[string]attachClaim)
}
