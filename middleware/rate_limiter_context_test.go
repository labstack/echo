// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
)

// ctxAwareStore implements both Allow and the optional AllowContext. AllowContext
// gives the store the request context so it can set response headers (e.g.
// Retry-After / X-RateLimit-*) — see #2961.
type ctxAwareStore struct {
	allowCalled    bool
	ctxAllowCalled bool
	allow          bool
}

func (s *ctxAwareStore) Allow(identifier string) (bool, error) {
	s.allowCalled = true
	return s.allow, nil
}

func (s *ctxAwareStore) AllowContext(c *echo.Context, identifier string) (bool, error) {
	s.ctxAllowCalled = true
	c.Response().Header().Set("Retry-After", "42")
	return s.allow, nil
}

// When the store implements AllowContext, the middleware must call it instead of
// Allow, so the store can set rate-limit headers on the response.
func TestRateLimiter_storeAllowContextIsPreferred(t *testing.T) {
	e := echo.New()
	store := &ctxAwareStore{allow: true}
	mw := RateLimiterWithConfig(RateLimiterConfig{
		Store:               store,
		IdentifierExtractor: func(c *echo.Context) (string, error) { return "id", nil },
	})
	handler := mw(func(c *echo.Context) error { return c.String(http.StatusOK, "ok") })

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	assert.NoError(t, handler(c))
	assert.True(t, store.ctxAllowCalled, "AllowContext should be called when implemented")
	assert.False(t, store.allowCalled, "Allow should not be called when AllowContext is implemented")
	assert.Equal(t, "42", rec.Header().Get("Retry-After"), "store should be able to set headers via the context")
}

// The built-in memory store implements AllowContext, so it sets X-RateLimit-Limit /
// X-RateLimit-Remaining on every request and Retry-After when the limit is hit (#2961).
func TestRateLimiterMemoryStore_AllowContextSetsHeaders(t *testing.T) {
	store := NewRateLimiterMemoryStoreWithConfig(RateLimiterMemoryStoreConfig{Rate: 1, Burst: 3})
	e := echo.New()
	e.GET("/", func(c *echo.Context) error { return c.String(http.StatusOK, "ok") },
		RateLimiterWithConfig(RateLimiterConfig{
			Store:               store,
			IdentifierExtractor: func(c *echo.Context) (string, error) { return "id", nil },
		}))

	do := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	// Burst of 3: each allowed request advertises the limit and decreasing remaining.
	for i := 0; i < 3; i++ {
		rec := do()
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "3", rec.Header().Get(HeaderXRateLimitLimit))
		assert.Equal(t, strconv.Itoa(2-i), rec.Header().Get(HeaderXRateLimitRemaining))
		assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))
	}

	// 4th request is denied: 429, remaining 0, and a Retry-After hint.
	rec := do()
	assert.Equal(t, http.StatusTooManyRequests, rec.Code)
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.NotEmpty(t, rec.Header().Get(echo.HeaderRetryAfter))
}

func TestRateLimiterMemoryStore_AllowContextUsesStoreClock(t *testing.T) {
	store := NewRateLimiterMemoryStoreWithConfig(RateLimiterMemoryStoreConfig{
		Rate:  0.1, // 1 token every 10 seconds
		Burst: 2,
	})
	now := time.Date(2009, time.November, 10, 23, 0, 0, 0, time.UTC)
	timeCalls := 0
	store.timeNow = func() time.Time {
		timeCalls++
		return now
	}

	e := echo.New()
	call := func() (bool, *httptest.ResponseRecorder) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		allowed, err := store.AllowContext(c, "user")
		assert.NoError(t, err)
		return allowed, rec
	}

	allowed, rec := call()
	assert.True(t, allowed)
	assert.Equal(t, "2", rec.Header().Get(HeaderXRateLimitLimit))
	assert.Equal(t, "1", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))
	assert.Equal(t, 1, timeCalls)

	allowed, rec = call()
	assert.True(t, allowed)
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))
	assert.Equal(t, 2, timeCalls)

	// Denied immediately: full 10s wait for next token, still a single timeNow call.
	allowed, rec = call()
	assert.False(t, allowed)
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Equal(t, "10", rec.Header().Get(echo.HeaderRetryAfter))
	assert.Equal(t, 3, timeCalls)

	// After 3s, 7s remain until the next token.
	now = now.Add(3 * time.Second)
	allowed, rec = call()
	assert.False(t, allowed)
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Equal(t, "7", rec.Header().Get(echo.HeaderRetryAfter))
	assert.Equal(t, 4, timeCalls)

	// After 10s total, a token is available again.
	now = now.Add(7 * time.Second)
	allowed, rec = call()
	assert.True(t, allowed)
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))
	assert.Equal(t, 5, timeCalls)
}

func TestRateLimiterMemoryStore_AllowContextZeroRateOmitsRetryAfter(t *testing.T) {
	store := NewRateLimiterMemoryStoreWithConfig(RateLimiterMemoryStoreConfig{
		Rate:  0,
		Burst: 1,
	})
	e := echo.New()

	call := func() (bool, *httptest.ResponseRecorder) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		allowed, err := store.AllowContext(c, "user")
		assert.NoError(t, err)
		return allowed, rec
	}

	allowed, rec := call()
	assert.True(t, allowed)
	assert.Equal(t, "1", rec.Header().Get(HeaderXRateLimitLimit))
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))

	// Denied with zero refill rate: no finite retry delay, so Retry-After must be omitted.
	allowed, rec = call()
	assert.False(t, allowed)
	assert.Equal(t, "1", rec.Header().Get(HeaderXRateLimitLimit))
	assert.Equal(t, "0", rec.Header().Get(HeaderXRateLimitRemaining))
	assert.Empty(t, rec.Header().Get(echo.HeaderRetryAfter))
}

func TestRateLimiterMemoryStore_AllowContextConcurrentDeniedDoesNotStealTokens(t *testing.T) {
	// Use a slow rate with the default wall clock so denied calls finish well
	// before a single token refills, exercising the real production path.
	store := NewRateLimiterMemoryStoreWithConfig(RateLimiterMemoryStoreConfig{
		Rate:  0.01, // 1 token every 100 seconds
		Burst: 1,
	})
	e := echo.New()

	// Consume the single burst token.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	allowed, err := store.AllowContext(e.NewContext(req, rec), "user")
	assert.NoError(t, err)
	assert.True(t, allowed)

	// Hammer AllowContext concurrently while denied.
	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	retryAfters := make([]string, workers)
	allowedFlags := make([]bool, workers)

	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			w := httptest.NewRecorder()
			ok, callErr := store.AllowContext(e.NewContext(r, w), "user")
			assert.NoError(t, callErr)
			allowedFlags[idx] = ok
			retryAfters[idx] = w.Header().Get(echo.HeaderRetryAfter)
		}(i)
	}
	close(start)
	wg.Wait()

	for i := range workers {
		assert.False(t, allowedFlags[i])
		secs, parseErr := strconv.Atoi(retryAfters[i])
		assert.NoError(t, parseErr)
		assert.Positive(t, secs)
		assert.LessOrEqual(t, secs, 100, "concurrent denied requests must not inflate Retry-After")
	}

	// Token balance must not have been driven negative by concurrent denied calls.
	store.mutex.Lock()
	tokens := store.visitors["user"].Tokens()
	store.mutex.Unlock()
	assert.GreaterOrEqual(t, tokens, 0.0, "denied requests must not leave negative token debt")
}
