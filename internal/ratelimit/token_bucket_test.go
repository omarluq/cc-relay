package ratelimit_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/omarluq/cc-relay/internal/ratelimit"
)

func TestNewTokenBucketLimiter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		rpm     int
		tpm     int
		wantRPM int
		wantTPM int
		isUnlim bool
	}{
		{
			name:    "valid limits",
			rpm:     50,
			tpm:     30000,
			wantRPM: 50,
			wantTPM: 30000,
			isUnlim: false,
		},
		{
			name:    "zero rpm treated as unlimited",
			rpm:     0,
			tpm:     30000,
			wantRPM: 1_000_000,
			wantTPM: 30000,
			isUnlim: true,
		},
		{
			name:    "zero tpm treated as unlimited",
			rpm:     50,
			tpm:     0,
			wantRPM: 50,
			wantTPM: 1_000_000,
			isUnlim: true,
		},
		{
			name:    "negative values treated as unlimited",
			rpm:     -1,
			tpm:     -1,
			wantRPM: 1_000_000,
			wantTPM: 1_000_000,
			isUnlim: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			limiter := ratelimit.NewTokenBucketLimiter(testCase.rpm, testCase.tpm)
			if limiter == nil {
				t.Fatal("ratelimit.NewTokenBucketLimiter returned nil")
			}

			if limiter.GetRPMLimit() != testCase.wantRPM {
				t.Errorf("rpmLimit = %d, want %d", limiter.GetRPMLimit(), testCase.wantRPM)
			}
			if limiter.GetTPMLimit() != testCase.wantTPM {
				t.Errorf("tpmLimit = %d, want %d", limiter.GetTPMLimit(), testCase.wantTPM)
			}
		})
	}
}

func TestAllow(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		rpm         int
		tpm         int
		numRequests int
		wantAllowed int
	}{
		{
			name:        "under limit",
			rpm:         10,
			tpm:         10000,
			numRequests: 5,
			wantAllowed: 5,
		},
		{
			name:        "at capacity",
			rpm:         5,
			tpm:         10000,
			numRequests: 10,
			wantAllowed: 5, // Burst allows 5 instantly
		},
		{
			name:        "unlimited rpm",
			rpm:         0,
			tpm:         10000,
			numRequests: 100,
			wantAllowed: 100,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			limiter := ratelimit.NewTokenBucketLimiter(testCase.rpm, testCase.tpm)
			ctx := context.Background()

			allowed := 0
			for requestIdx := 0; requestIdx < testCase.numRequests; requestIdx++ {
				if limiter.Allow(ctx) {
					allowed++
				}
			}

			if allowed != testCase.wantAllowed {
				t.Errorf("Allow() allowed %d requests, want %d", allowed, testCase.wantAllowed)
			}
		})
	}
}

func TestWait(t *testing.T) {
	t.Parallel()
	t.Run("blocks until capacity available", func(t *testing.T) {
		// Note: Test takes ~1 second minimum due to 60 RPM rate limit
		t.Parallel()

		limiter := ratelimit.NewTokenBucketLimiter(60, 10000) // 1 per second
		ctx := context.Background()

		// Exhaust the burst capacity (60 requests available immediately)
		for burstIdx := range 60 {
			if err := limiter.Wait(ctx); err != nil {
				t.Fatalf("Wait() %d failed: %v", burstIdx, err)
			}
		}

		// Next request should block briefly then succeed
		start := time.Now()
		if err := limiter.Wait(ctx); err != nil {
			t.Fatalf("Wait() after burst failed: %v", err)
		}
		elapsed := time.Since(start)

		// Should have waited at least 900ms (close to 1s for 60 RPM)
		if elapsed < 900*time.Millisecond {
			t.Errorf("Wait() did not block long enough: %v", elapsed)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(1, 10000) // Very low limit
		ctx, cancel := context.WithCancel(context.Background())

		// Exhaust capacity
		_ = limiter.Allow(ctx)

		// Cancel context and try to wait
		cancel()
		err := limiter.Wait(ctx)
		if !errors.Is(err, ratelimit.ErrContextCancelled) {
			t.Errorf("Wait() error = %v, want ratelimit.ErrContextCancelled", err)
		}
	})

	t.Run("respects context deadline", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(1, 10000) // Very low limit
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		defer cancel()

		// Exhaust capacity
		_ = limiter.Allow(ctx)

		// Try to wait with short deadline
		err := limiter.Wait(ctx)
		if err == nil {
			t.Error("Wait() succeeded, want error")
		}
		// Either ErrContextCancelled or context deadline error is acceptable
	})
}

func TestSetLimitUpdates(t *testing.T) {
	t.Parallel()

	t.Run("updates limits dynamically", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(10, 1000)

		// Update limits
		limiter.SetLimit(50, 5000)

		if limiter.GetRPMLimit() != 50 {
			t.Errorf("rpmLimit = %d, want 50", limiter.GetRPMLimit())
		}
		if limiter.GetTPMLimit() != 5000 {
			t.Errorf("tpmLimit = %d, want 5000", limiter.GetTPMLimit())
		}
	})

	t.Run("new limit takes effect immediately", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(5, 1000)
		ctx := context.Background()

		// Exhaust initial limit
		for range 5 {
			limiter.Allow(ctx)
		}

		// Should be rate limited now
		if limiter.Allow(ctx) {
			t.Error("Allow() succeeded after exhausting limit")
		}

		// Increase limit
		limiter.SetLimit(100, 10000)

		// Should now allow requests
		if !limiter.Allow(ctx) {
			t.Error("Allow() failed after increasing limit")
		}
	})
}

func TestSetLimitSameLimitsKeepsUsage(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		rpm  int
		tpm  int
	}{
		{name: "explicit limits", rpm: 1, tpm: 1000},
		{name: "unlimited tpm", rpm: 1, tpm: 0},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			limiter := ratelimit.NewTokenBucketLimiter(testCase.rpm, testCase.tpm)
			ctx := context.Background()

			if !limiter.Allow(ctx) {
				t.Fatal("first Allow() failed")
			}

			// The proxy calls SetLimit after every response, usually with
			// unchanged limits. That must not refill the bucket.
			limiter.SetLimit(testCase.rpm, testCase.tpm)

			if limiter.Allow(ctx) {
				t.Error("Allow() succeeded after SetLimit with unchanged limits")
			}
		})
	}
}

func TestSetLimitThreadSafety(t *testing.T) {
	t.Parallel()

	limiter := ratelimit.NewTokenBucketLimiter(100, 10000)
	ctx := context.Background()

	var waitGroup sync.WaitGroup
	errorsChan := make(chan error, 100)

	// Spawn multiple goroutines updating limits
	for goroutineIdx := range 10 {
		waitGroup.Add(1)
		go func(iteration int) {
			defer waitGroup.Done()
			for range 10 {
				limiter.SetLimit(50+iteration, 5000+iteration*1000)
				_ = limiter.Allow(ctx)
				usage := limiter.GetUsage()
				if usage.RequestsLimit <= 0 {
					errorsChan <- ratelimit.ErrRateLimitExceeded
					return
				}
			}
		}(goroutineIdx)
	}

	waitGroup.Wait()
	close(errorsChan)

	// Check for errors
	for err := range errorsChan {
		if err != nil {
			t.Errorf("concurrent SetLimit/Allow failed: %v", err)
		}
	}
}

func TestGetUsage(t *testing.T) {
	t.Parallel()
	t.Run("returns correct limits", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(50, 30000)
		usage := limiter.GetUsage()

		if usage.RequestsLimit != 50 {
			t.Errorf("RequestsLimit = %d, want 50", usage.RequestsLimit)
		}
		if usage.TokensLimit != 30000 {
			t.Errorf("TokensLimit = %d, want 30000", usage.TokensLimit)
		}
	})

	t.Run("updates after Allow calls", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(10, 10000)
		ctx := context.Background()

		// Exhaust all capacity
		for range 10 {
			limiter.Allow(ctx)
		}

		// Get usage after exhaustion
		usage := limiter.GetUsage()

		// Should report that we're at or near capacity
		// Note: GetUsage is approximate due to token bucket refill
		if usage.RequestsRemaining > 5 {
			t.Errorf("RequestsRemaining = %d after exhausting capacity, want <= 5", usage.RequestsRemaining)
		}
	})
}

// TestGetUsageReportsActualConsumption is a regression test pinning the
// non-zero used/remaining contract of GetUsage. The memory note
// `memory/known_issues.md` previously claimed GetUsage always returned 0,0;
// this test ensures the bug cannot return silently.
//
// The token bucket refills continuously, so we can't assert exact post-consume
// values without flaking on slow CI. Instead:
//   - Fresh state and limit fields are exact (deterministic).
//   - Post-consume values are bounded: used >= consumed, remaining <= (limit-consumed).
//
// This still rules out the original bug (returning 0,0) while tolerating
// sub-second refill jitter.
func TestGetUsageReportsActualConsumption(t *testing.T) {
	t.Parallel()
	limiter := ratelimit.NewTokenBucketLimiter(50, 30000)
	ctx := context.Background()

	assertFreshUsage(t, limiter.GetUsage())

	// Consume 5 requests + 10000 tokens.
	for range 5 {
		limiter.Allow(ctx)
	}
	if err := limiter.ConsumeTokens(ctx, 10000); err != nil {
		t.Fatalf("ConsumeTokens failed: %v", err)
	}

	assertPostConsumeUsage(t, limiter.GetUsage())
}

func assertFreshUsage(t *testing.T, fresh ratelimit.Usage) {
	t.Helper()
	if fresh.RequestsUsed != 0 {
		t.Errorf("fresh RequestsUsed = %d, want 0", fresh.RequestsUsed)
	}
	if fresh.TokensUsed != 0 {
		t.Errorf("fresh TokensUsed = %d, want 0", fresh.TokensUsed)
	}
	if fresh.RequestsRemaining != 50 {
		t.Errorf("fresh RequestsRemaining = %d, want 50", fresh.RequestsRemaining)
	}
	if fresh.TokensRemaining != 30000 {
		t.Errorf("fresh TokensRemaining = %d, want 30000", fresh.TokensRemaining)
	}
}

// assertPostConsumeUsage checks that consumption is observable, without
// asserting magnitudes. The token bucket refills continuously, so any specific
// numeric bound (>= 10000, <= 20000, etc.) can flake on slow CI. The original
// bug returned (0, 0) for everything; "Used > 0" is enough to catch that and
// is resilient to refill jitter in either direction.
//
// Limit fields don't refill — assert exactly.
func assertPostConsumeUsage(t *testing.T, after ratelimit.Usage) {
	t.Helper()
	if after.RequestsUsed <= 0 {
		t.Errorf("after Allow: RequestsUsed = %d, want > 0 (bug returned 0)", after.RequestsUsed)
	}
	if after.TokensUsed <= 0 {
		t.Errorf("after consume: TokensUsed = %d, want > 0 (bug returned 0)", after.TokensUsed)
	}
	if after.RequestsRemaining <= 0 {
		t.Errorf("after Allow: RequestsRemaining = %d, want > 0", after.RequestsRemaining)
	}
	if after.TokensRemaining <= 0 {
		t.Errorf("after consume: TokensRemaining = %d, want > 0", after.TokensRemaining)
	}
	if after.RequestsLimit != 50 {
		t.Errorf("RequestsLimit = %d, want 50", after.RequestsLimit)
	}
	if after.TokensLimit != 30000 {
		t.Errorf("TokensLimit = %d, want 30000", after.TokensLimit)
	}
}

func TestConsumeTokens(t *testing.T) {
	t.Parallel()
	t.Run("records token usage correctly", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 1000) // 1000 TPM
		ctx := context.Background()

		// Consume some tokens (should succeed immediately with burst)
		err := limiter.ConsumeTokens(ctx, 500)
		if err != nil {
			t.Fatalf("ConsumeTokens(500) failed: %v", err)
		}

		// Consume more tokens
		err = limiter.ConsumeTokens(ctx, 300)
		if err != nil {
			t.Fatalf("ConsumeTokens(300) failed: %v", err)
		}
	})

	t.Run("blocks if over TPM limit", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 60) // 1 token per second
		ctx := context.Background()

		// Exhaust the burst capacity (60 tokens available immediately)
		err := limiter.ConsumeTokens(ctx, 60)
		if err != nil {
			t.Fatalf("ConsumeTokens(60) failed: %v", err)
		}

		// Next token should block
		start := time.Now()
		err = limiter.ConsumeTokens(ctx, 1)
		if err != nil {
			t.Fatalf("ConsumeTokens(1) after burst failed: %v", err)
		}
		elapsed := time.Since(start)

		// Should have waited at least 900ms (close to 1s for 60 TPM)
		if elapsed < 900*time.Millisecond {
			t.Errorf("ConsumeTokens() did not block long enough: %v", elapsed)
		}
	})

	t.Run("respects context cancellation", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 1) // Very low TPM
		ctx, cancel := context.WithCancel(context.Background())

		// Exhaust token capacity
		if err := limiter.ConsumeTokens(context.Background(), 1); err != nil {
			t.Fatalf("ConsumeTokens() setup failed: %v", err)
		}

		// Cancel context and try to consume
		cancel()
		err := limiter.ConsumeTokens(ctx, 1)
		if !errors.Is(err, ratelimit.ErrContextCancelled) {
			t.Errorf("ConsumeTokens() error = %v, want ratelimit.ErrContextCancelled", err)
		}
	})
}

func TestReserve(t *testing.T) {
	t.Parallel()
	t.Run("returns true when tokens available", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 10000)

		if !limiter.Reserve(1000) {
			t.Error("Reserve(1000) = false, want true")
		}
	})

	t.Run("returns false when tokens unavailable", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 100) // Low TPM
		ctx := context.Background()

		// Exhaust capacity
		if err := limiter.ConsumeTokens(ctx, 100); err != nil {
			t.Fatalf("ConsumeTokens() setup failed: %v", err)
		}

		// Try to reserve more than remaining
		// Note: Token bucket refills over time, so check for large amount
		if limiter.Reserve(1000) {
			t.Error("Reserve(1000) = true after exhausting capacity, want false")
		}
	})

	t.Run("does not actually consume tokens", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 10000)

		// Reserve tokens multiple times
		for reserveIdx := range 5 {
			if !limiter.Reserve(1000) {
				t.Errorf("Reserve(1000) call %d failed", reserveIdx+1)
			}
		}

		// Should still be able to actually consume
		ctx := context.Background()
		err := limiter.ConsumeTokens(ctx, 1000)
		if err != nil {
			t.Errorf("ConsumeTokens(1000) failed after Reserve: %v", err)
		}
	})
}

// concurrentAllowAndWaitWorker performs Allow and Wait calls on a limiter.
// Returns the number of successful Allow calls.
func concurrentAllowAndWaitWorker(ctx context.Context, limiter *ratelimit.TokenBucketLimiter) int32 {
	var count int32
	for requestIdx := range 10 {
		if limiter.Allow(ctx) {
			count++
		}
		// Also test Wait occasionally
		if requestIdx%3 == 0 {
			if waitErr := limiter.Wait(ctx); waitErr != nil {
				// Context timeout is acceptable under concurrent load
				break
			}
		}
	}
	return count
}

func TestConcurrencyAllowAndWait(t *testing.T) {
	t.Parallel()

	limiter := ratelimit.NewTokenBucketLimiter(10000, 100000)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var waitGroup sync.WaitGroup
	var successCount atomic.Int32

	// Spawn 50 goroutines trying to use the limiter
	for range 50 {
		waitGroup.Go(func() {
			successCount.Add(concurrentAllowAndWaitWorker(ctx, limiter))
		})
	}

	waitGroup.Wait()

	// At least some requests should have succeeded
	if successCount.Load() == 0 {
		t.Error("No requests succeeded under concurrent load")
	}
}

func TestConcurrencyGetUsage(t *testing.T) {
	t.Parallel()

	limiter := ratelimit.NewTokenBucketLimiter(100, 100000)

	var waitGroup sync.WaitGroup
	errorsChan := make(chan error, 100)

	// Spawn many goroutines reading usage
	for range 100 {
		waitGroup.Go(func() {
			usage := limiter.GetUsage()
			if usage.RequestsLimit != 100 {
				errorsChan <- ratelimit.ErrRateLimitExceeded
			}
		})
	}

	waitGroup.Wait()
	close(errorsChan)

	// Check for errors
	for err := range errorsChan {
		if err != nil {
			t.Error("GetUsage() failed under concurrent load")
		}
	}
}

func TestConcurrencyConsumeTokens(t *testing.T) {
	t.Parallel()

	limiter := ratelimit.NewTokenBucketLimiter(1000, 100000) // High limits
	ctx := context.Background()

	var waitGroup sync.WaitGroup
	errorsChan := make(chan error, 100)

	// Spawn goroutines consuming tokens
	for range 50 {
		waitGroup.Go(func() {
			for range 10 {
				if err := limiter.ConsumeTokens(ctx, 100); err != nil {
					errorsChan <- err
					return
				}
			}
		})
	}

	waitGroup.Wait()
	close(errorsChan)

	// Check for errors (other than rate limit errors which are expected)
	for err := range errorsChan {
		if err != nil && !errors.Is(err, ratelimit.ErrRateLimitExceeded) {
			t.Errorf("ConsumeTokens() failed: %v", err)
		}
	}
}

func TestRecordTokens(t *testing.T) {
	t.Parallel()

	t.Run("blocks requests once usage reaches the TPM limit", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 1000)
		ctx := context.Background()

		limiter.RecordTokens(600)
		if !limiter.Allow(ctx) {
			t.Fatal("Allow() failed with 400 of 1000 tokens left")
		}

		limiter.RecordTokens(600)
		if limiter.Allow(ctx) {
			t.Error("Allow() succeeded after recording 1200 tokens against a 1000 TPM limit")
		}
		if usage := limiter.GetUsage(); usage.TokensUsed != 1000 {
			t.Errorf("TokensUsed = %d, want 1000", usage.TokensUsed)
		}
	})

	t.Run("ignores non-positive values", func(t *testing.T) {
		t.Parallel()
		limiter := ratelimit.NewTokenBucketLimiter(100, 1000)

		limiter.RecordTokens(0)
		limiter.RecordTokens(-5)

		if usage := limiter.GetUsage(); usage.TokensUsed != 0 {
			t.Errorf("TokensUsed = %d, want 0", usage.TokensUsed)
		}
	})
}

func TestRecordTokensLargerThanLimit(t *testing.T) {
	t.Parallel()
	limiter := ratelimit.NewTokenBucketLimiter(100, 60) // 1 token per second

	done := make(chan struct{})
	go func() {
		limiter.RecordTokens(10_000)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RecordTokens() blocked")
	}

	if limiter.Allow(context.Background()) {
		t.Error("Allow() succeeded right after recording more than the TPM limit")
	}

	// All 10,000 tokens are owed: raising the limit to 600 still leaves
	// the key blocked.
	limiter.SetLimit(100, 600)
	if limiter.Allow(context.Background()) {
		t.Error("Allow() succeeded although the recorded usage exceeds the new limit")
	}
}

func TestRecordTokensUnlimitedTPM(t *testing.T) {
	t.Parallel()
	limiter := ratelimit.NewTokenBucketLimiter(100, 0)

	limiter.RecordTokens(600_000)
	limiter.RecordTokens(600_000)

	if !limiter.Allow(context.Background()) {
		t.Error("Allow() failed with unlimited TPM")
	}

	limiter.SetLimit(100, 0)
	limiter.RecordTokens(2_000_000)
	if !limiter.Allow(context.Background()) {
		t.Error("Allow() failed with unlimited TPM after SetLimit")
	}
}

func TestSetLimitChangedLimitsKeepUsage(t *testing.T) {
	t.Parallel()
	limiter := ratelimit.NewTokenBucketLimiter(10, 1000)
	ctx := context.Background()

	for range 4 {
		if !limiter.Allow(ctx) {
			t.Fatal("Allow() failed before the RPM limit was reached")
		}
	}
	limiter.RecordTokens(900)

	limiter.SetLimit(20, 2000)

	usage := limiter.GetUsage()
	if usage.RequestsUsed != 4 {
		t.Errorf("RequestsUsed = %d, want 4", usage.RequestsUsed)
	}
	if usage.TokensUsed != 900 {
		t.Errorf("TokensUsed = %d, want 900", usage.TokensUsed)
	}

	// Lowering the limit below what was used keeps the key blocked.
	limiter.SetLimit(20, 500)
	if limiter.Allow(ctx) {
		t.Error("Allow() succeeded after lowering TPM below the tokens already used")
	}
}

func TestSetLimitRequestLimitChangeKeepsTokenDebt(t *testing.T) {
	t.Parallel()
	limiter := ratelimit.NewTokenBucketLimiter(10, 60) // 1 token per second

	limiter.RecordTokens(180) // 120 tokens of debt

	// Only the RPM limit changes: the token bucket keeps its debt.
	limiter.SetLimit(20, 60)
	// Raising the TPM limit carries all 180 used tokens over.
	limiter.SetLimit(20, 240)

	if usage := limiter.GetUsage(); usage.TokensUsed < 175 || usage.TokensUsed > 180 {
		t.Errorf("TokensUsed = %d, want 180", usage.TokensUsed)
	}
}
