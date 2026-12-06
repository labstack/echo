// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
)

// Two rules that both match the same request must rewrite it to the same path on every request,
// and the more specific rule must win.
func TestRewriteOverlappingRulesAreDeterministic(t *testing.T) {
	e := echo.New()
	e.Pre(RewriteWithConfig(RewriteConfig{
		Rules: map[string]string{
			"/api/*":    "/$1",
			"/api/v1/*": "/v2/$1",
		},
	}))

	seen := map[string]int{}
	for range 200 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		seen[req.URL.Path]++
	}

	assert.Len(t, seen, 1, "GET /api/v1/users was rewritten to different paths across identical requests: %v", seen)
	assert.Contains(t, seen, "/v2/users")
}

// The same for the proxy rewrite rules: the upstream path must not change between requests.
func TestProxyRewriteOverlappingRulesAreDeterministic(t *testing.T) {
	seen := make(chan string, 200)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen <- r.URL.Path
	}))
	defer backend.Close()

	e := echo.New()
	e.Use(ProxyWithConfig(ProxyConfig{
		Rewrite: map[string]string{
			"/api/*":    "/$1",
			"/api/v1/*": "/v2/$1",
		},
		Balancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: mustParseURL(t, backend.URL)}}),
	}))

	paths := map[string]int{}
	for range 200 {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/users", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		paths[<-seen]++
	}

	assert.Len(t, paths, 1, "the upstream path changed between identical requests: %v", paths)
	assert.Contains(t, paths, "/v2/users")
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	assert.NoError(t, err)
	return u
}

// Rules whose compiled patterns are identical are still applied in the same order on every build.
func TestCompileRewriteRulesIsFullyDeterministic(t *testing.T) {
	ruleMaps := []map[*regexp.Regexp]string{
		{
			regexp.MustCompile("^/same$"): "/first",
			regexp.MustCompile("^/same$"): "/second",
		},
	}

	first := compileRewriteRules(ruleMaps...)
	assert.Len(t, first, 2)
	for range 100 {
		assert.Equal(t, first, compileRewriteRules(ruleMaps...))
	}
}

// Patterns of equal compiled length are ordered by their text, and the order is the same in every middleware
// instance. It is a stable order, not a specificity ranking: the wildcard sorts before the literal here, and the
// doc comment on RewriteConfig.Rules says so.
func TestRewriteEqualLengthPatternsOrderByPatternText(t *testing.T) {
	build := func() *echo.Echo {
		e := echo.New()
		e.Pre(RewriteWithConfig(RewriteConfig{
			Rules: map[string]string{
				"/users/admin": "/admin",
				"/users/*":     "/wild/$1",
			},
		}))
		return e
	}

	seen := map[string]int{}
	for range 5 {
		e := build()
		for range 20 {
			req := httptest.NewRequest(http.MethodGet, "/users/admin", nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			seen[req.URL.Path]++
		}
	}

	assert.Len(t, seen, 1, "GET /users/admin was rewritten to different paths: %v", seen)
	assert.Contains(t, seen, "/wild/admin")
}
