package ratelimit

import (
	"context"
	"math"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

// TokenBucketLimiter implements RateLimiter using golang.org/x/time/rate.
//
// It uses two separate token bucket limiters:
//   - requestLimiter: tracks requests per minute (RPM)
//   - tokenLimiter: tracks tokens per minute (TPM)
//
// The token bucket algorithm provides smooth rate limiting without the
// boundary burst problem of fixed windows. Burst is set equal to the limit
// to allow consuming the full minute's capacity instantly, then refilling gradually.
//
// Thread safety: All methods are safe for concurrent use.
type TokenBucketLimiter struct {
	requestLimiter *rate.Limiter
	tokenLimiter   *rate.Limiter
	rpmLimit       int
	tpmLimit       int
	mu             sync.RWMutex // Protects limit fields and limiter updates
	tpmUnlimited   bool         // TPM configured as unlimited: usage is not enforced
}

// NewTokenBucketLimiter creates a new token bucket rate limiter.
//
// Parameters:
//   - rpm: requests per minute limit (0 or negative = unlimited)
//   - tpm: tokens per minute limit (0 or negative = unlimited)
//
// The limiters are configured with:
//   - Rate: limit/60.0 (convert per-minute to per-second)
//   - Burst: limit (allow full minute's capacity instantly)
//
// Zero or negative limits are treated as "unlimited" by setting a very high limit.
func NewTokenBucketLimiter(rpm, tpm int) *TokenBucketLimiter {
	const unlimitedRate = 1_000_000 // Very high rate for "unlimited"

	// Handle zero/negative values as unlimited
	if rpm <= 0 {
		rpm = unlimitedRate
	}
	tpmUnlimited := tpm <= 0
	if tpmUnlimited {
		tpm = unlimitedRate
	}

	return &TokenBucketLimiter{
		requestLimiter: rate.NewLimiter(rate.Limit(float64(rpm)/60.0), rpm),
		tokenLimiter:   rate.NewLimiter(rate.Limit(float64(tpm)/60.0), tpm),
		rpmLimit:       rpm,
		tpmLimit:       tpm,
		mu:             sync.RWMutex{},
		tpmUnlimited:   tpmUnlimited,
	}
}

// Allow checks if a request is allowed under the current RPM and TPM limits.
// This is a non-blocking operation.
//
// Token usage is only known after the response, so the TPM check does not
// reserve anything: it rejects the request while usage recorded via
// RecordTokens or ConsumeTokens has used up the token bucket, and lets it
// through again once the bucket has refilled. An unlimited TPM is not checked.
func (l *TokenBucketLimiter) Allow(_ context.Context) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if !l.tpmUnlimited && l.tokenLimiter.Tokens() < 1 {
		return false
	}
	return l.requestLimiter.Allow()
}

// Wait blocks until a request is allowed or the context is canceled.
// Returns ErrContextCancelled if the context is canceled while waiting.
func (l *TokenBucketLimiter) Wait(ctx context.Context) error {
	l.mu.RLock()
	limiter := l.requestLimiter
	l.mu.RUnlock()

	if err := limiter.Wait(ctx); err != nil {
		if ctx.Err() != nil {
			return ErrContextCancelled
		}
		return err
	}
	return nil
}

// SetLimit updates the rate limits dynamically.
// This is used to learn actual limits from provider response headers.
//
// The method is thread-safe. When a limit changes it creates a new limiter
// for it with the updated rate and carries over what was already used
// (including token usage beyond the limit), so a limit change does not
// refill the bucket. Limiters whose limit is unchanged are kept as they are.
// Zero or negative values are treated as unlimited.
func (l *TokenBucketLimiter) SetLimit(rpm, tpm int) {
	const unlimitedRate = 1_000_000

	// Handle zero/negative values as unlimited
	if rpm <= 0 {
		rpm = unlimitedRate
	}
	tpmUnlimited := tpm <= 0
	if tpmUnlimited {
		tpm = unlimitedRate
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	// KeyPool calls this after every response, usually with the same limits.
	// Recreating a limiter would refill its bucket.
	now := time.Now()
	if rpm != l.rpmLimit {
		l.requestLimiter = resizeLimiter(l.requestLimiter, l.rpmLimit, rpm, now)
		l.rpmLimit = rpm
	}
	if tpm != l.tpmLimit || tpmUnlimited != l.tpmUnlimited {
		l.tokenLimiter = resizeLimiter(l.tokenLimiter, l.tpmLimit, tpm, now)
		l.tpmLimit = tpm
		l.tpmUnlimited = tpmUnlimited
	}
}

// resizeLimiter returns a limiter for newLimit per minute that starts with
// the usage already counted against the old limiter.
func resizeLimiter(old *rate.Limiter, oldLimit, newLimit int, now time.Time) *rate.Limiter {
	limiter := rate.NewLimiter(rate.Limit(float64(newLimit)/60.0), newLimit)
	reserveDebt(limiter, int(math.Ceil(float64(oldLimit)-old.TokensAt(now))), newLimit, now)
	return limiter
}

// reserveDebt takes n tokens from the limiter without waiting, letting the
// bucket go as far into debt as needed. ReserveN fails for more than the
// burst, so larger amounts are reserved in burst-sized parts.
func reserveDebt(limiter *rate.Limiter, n, burst int, now time.Time) {
	for n > 0 {
		part := min(n, burst)
		limiter.ReserveN(now, part)
		n -= part
	}
}

// GetUsage returns the current usage statistics.
//
// Note: golang.org/x/time/rate doesn't expose remaining tokens directly.
// We approximate by checking if a burst-sized reservation would succeed.
// This is accurate enough for key selection strategies.
func (l *TokenBucketLimiter) GetUsage() Usage {
	l.mu.RLock()
	defer l.mu.RUnlock()

	requestsRemaining := clampUsage(int(l.requestLimiter.Tokens()), l.rpmLimit)
	tokensRemaining := clampUsage(int(l.tokenLimiter.Tokens()), l.tpmLimit)

	return Usage{
		RequestsUsed:      l.rpmLimit - requestsRemaining,
		RequestsLimit:     l.rpmLimit,
		TokensUsed:        l.tpmLimit - tokensRemaining,
		TokensLimit:       l.tpmLimit,
		RequestsRemaining: requestsRemaining,
		TokensRemaining:   tokensRemaining,
	}
}

func clampUsage(remaining, limit int) int {
	if remaining < 0 {
		return 0
	}
	if remaining > limit {
		return limit
	}
	return remaining
}

// Reserve checks if a specific number of tokens can be reserved.
// This is a non-blocking optimistic check used before making the request.
//
// Note: This doesn't actually reserve the tokens - it just checks availability.
// Actual consumption happens via ConsumeTokens after the response.
func (l *TokenBucketLimiter) Reserve(tokens int) bool {
	l.mu.RLock()
	defer l.mu.RUnlock()

	// Check if we can reserve the tokens without waiting
	reservation := l.tokenLimiter.ReserveN(time.Now(), tokens)
	if !reservation.OK() {
		return false
	}

	// Cancel the reservation - we're just checking, not consuming
	reservation.Cancel()
	return true
}

// ConsumeTokens records actual token usage after a response is received.
// This blocks if consuming the tokens would exceed the TPM limit.
//
// Returns ErrContextCancelled if the context is canceled while waiting.
func (l *TokenBucketLimiter) ConsumeTokens(ctx context.Context, tokens int) error {
	l.mu.RLock()
	limiter := l.tokenLimiter
	l.mu.RUnlock()

	if err := limiter.WaitN(ctx, tokens); err != nil {
		if ctx.Err() != nil {
			return ErrContextCancelled
		}
		return err
	}
	return nil
}

// RecordTokens records token usage from a completed response without blocking.
//
// Usage beyond the remaining capacity puts the bucket into debt, and Allow
// rejects requests until it has refilled, even when a single response used
// more than a minute's limit.
// Non-positive values and an unlimited TPM are ignored.
func (l *TokenBucketLimiter) RecordTokens(tokens int) {
	if tokens <= 0 {
		return
	}

	l.mu.RLock()
	defer l.mu.RUnlock()

	if l.tpmUnlimited {
		return
	}
	reserveDebt(l.tokenLimiter, tokens, l.tpmLimit, time.Now())
}
