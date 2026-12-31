// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package middleware

import (
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
)

// Skipper defines a function to skip middleware. Returning true skips processing the middleware.
type Skipper func(c *echo.Context) bool

// BeforeFunc defines a function which is executed just before the middleware.
type BeforeFunc func(c *echo.Context)

func captureTokens(pattern *regexp.Regexp, input string) *strings.Replacer {
	groups := pattern.FindAllStringSubmatch(input, -1)
	if groups == nil {
		return nil
	}
	values := groups[0][1:]
	replace := make([]string, 2*len(values))
	for i, v := range values {
		j := 2 * i
		replace[j] = "$" + strconv.Itoa(i+1)
		replace[j+1] = v
	}
	return strings.NewReplacer(replace...)
}

func rewriteRuleRegex(pattern string) *regexp.Regexp {
	pattern = regexp.QuoteMeta(pattern)
	pattern = strings.ReplaceAll(pattern, `\*`, "(.*?)")
	if strings.HasPrefix(pattern, `\^`) {
		pattern = strings.ReplaceAll(pattern, `\^`, "^")
	}
	return regexp.MustCompile(pattern + "$")
}

// rewriteRule is a single compiled rewrite rule: the pattern to match and the target to rewrite to.
// pattern is the rule as configured (the Rules key, or the RegexRules pattern), which is what the
// evaluation order is derived from; the compiled form alone does not preserve specificity, as a
// wildcard expands to a capture group whose length can coincide with a literal segment.
type rewriteRule struct {
	re       *regexp.Regexp
	to       string
	pattern  string
	isRegex  bool
	wildcard int // number of '*' wildcards in pattern; only meaningful for non-regex rules
}

func plainRewriteRules(rules map[string]string) []rewriteRule {
	ordered := make([]rewriteRule, 0, len(rules))
	for pattern, to := range rules {
		ordered = append(ordered, rewriteRule{
			re:       rewriteRuleRegex(pattern),
			to:       to,
			pattern:  pattern,
			wildcard: strings.Count(pattern, "*"),
		})
	}
	return ordered
}

func regexRewriteRules(rules map[*regexp.Regexp]string) []rewriteRule {
	ordered := make([]rewriteRule, 0, len(rules))
	for re, to := range rules {
		ordered = append(ordered, rewriteRule{
			re:      re,
			to:      to,
			pattern: re.String(),
			isRegex: true,
		})
	}
	return ordered
}

// orderedRewriteRules sorts rules into their evaluation order, most specific first, using one
// total ordering that applies to plain and regex rules alike, so the result cannot depend on
// the order the rules were read out of their maps:
//
//  1. a plain rule without wildcards (an exact rule) wins over any rule with a wildcard;
//  2. among the remaining rules, the one with the longest literal part (for a regex rule,
//     the whole pattern) wins;
//  3. remaining ties are broken by the configured pattern, the compiled pattern, and the
//     target.
//
// Every comparison is made on the same key, so the ordering is transitive: no combination of
// plain and regex rules can form a cycle, and the same rule wins on every request and in every
// middleware instance. The order has to be deterministic, as ranging over the rules map directly
// would evaluate the rules in a random order and overlapping rules could then rewrite identical
// requests to different paths.
func orderedRewriteRules(rules []rewriteRule) []rewriteRule {
	// hasWildcard reports whether the rule is a pattern rather than an exact literal. A regex
	// rule is always a pattern, even when its pattern happens to match only one path.
	hasWildcard := func(rule rewriteRule) bool {
		return rule.isRegex || rule.wildcard > 0
	}
	literalLen := func(rule rewriteRule) int {
		if rule.isRegex {
			return len(rule.pattern)
		}
		return len(rule.pattern) - rule.wildcard
	}
	sort.Slice(rules, func(i, j int) bool {
		a, b := rules[i], rules[j]
		if wa, wb := hasWildcard(a), hasWildcard(b); wa != wb {
			return !wa
		}
		if la, lb := literalLen(a), literalLen(b); la != lb {
			return la > lb
		}
		if a.pattern != b.pattern {
			return a.pattern < b.pattern
		}
		if ra, rb := a.re.String(), b.re.String(); ra != rb {
			return ra < rb
		}
		return a.to < b.to
	})
	return rules
}

// rewriteURL rewrites req.URL with the first matching rule in the given order (see orderedRewriteRules).
//
// With routed set (the router has already chosen a route), the target is applied as a literal path and query
// instead of being resolved with req.URL.Parse, and a target with a "." or ".." segment or a leading "//" is rejected.
// Resolving those after routing would move the request to a path that the router never matched, for example from an
// unprotected /api/* route to a protected /api/admin group (GHSA-w5j2-g3fc-pwr6).
func rewriteURL(rewriteRules []rewriteRule, req *http.Request, routed bool) error {
	if len(rewriteRules) == 0 {
		return nil
	}

	// Depending how HTTP request is sent RequestURI could contain Scheme://Host/path or be just /path.
	// We only want to use path part for rewriting and therefore trim prefix if it exists
	rawURI := req.RequestURI
	if rawURI != "" && rawURI[0] != '/' {
		prefix := ""
		if req.URL.Scheme != "" {
			prefix = req.URL.Scheme + "://"
		}
		if req.URL.Host != "" {
			prefix += req.URL.Host // host or host:port
		}
		if prefix != "" {
			rawURI = strings.TrimPrefix(rawURI, prefix)
		}
	}

	rawPath, rawQuery, _ := strings.Cut(rawURI, "?")
	for _, rule := range rewriteRules {
		// A plain rule is anchored at its end, so with the query in the input it would match the end of the query
		// instead of the path. Match the path alone and add the query to the target. A trailing asterisk captures the
		// query, and regex rules and rules with a "?" can handle it themselves, so these get the path with the query.
		pathOnly := !rule.isRegex && !strings.HasSuffix(rule.pattern, "*") && !strings.Contains(rule.pattern, "?")
		input := rawURI
		if pathOnly {
			input = rawPath
		}
		replacer := captureTokens(rule.re, input)
		if replacer == nil {
			continue
		}

		target := replacer.Replace(rule.to)
		if routed {
			if err := setRewriteTargetLiterally(req, target); err != nil {
				return err
			}
		} else {
			url, err := req.URL.Parse(target)
			if err != nil {
				return err
			}
			req.URL = url
		}
		// Parse keeps the query of req.URL for an empty or fragment-only target, so it must not be added again.
		keepsQuery := target == "" || target[0] == '#'
		if pathOnly && rawQuery != "" && !keepsQuery {
			if req.URL.RawQuery != "" {
				req.URL.RawQuery += "&"
			}
			req.URL.RawQuery += rawQuery
		}
		return nil // rewrite only once
	}
	return nil
}

// setRewriteTargetLiterally sets the path and query of req.URL to target without resolving it.
func setRewriteTargetLiterally(req *http.Request, target string) error {
	target, _, _ = strings.Cut(target, "#") // a fragment is never sent, as with req.URL.Parse
	rawPath, rawQuery, _ := strings.Cut(target, "?")
	decoded, err := url.PathUnescape(rawPath)
	if err != nil || !strings.HasPrefix(decoded, "/") || strings.HasPrefix(decoded, "//") || hasDotSegment(decoded) {
		return echo.ErrBadRequest
	}
	u := *req.URL
	u.Path = decoded
	u.RawPath = ""
	if u.EscapedPath() != rawPath {
		u.RawPath = rawPath // EscapedPath uses RawPath only when it is a valid encoding of Path
	}
	u.RawQuery = rawQuery
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	req.URL = &u
	return nil
}

// hasDotSegment reports whether decoded URL path p has a "." or ".." segment.
func hasDotSegment(p string) bool {
	for segment := range strings.SplitSeq(p, "/") {
		if segment == "." || segment == ".." {
			return true
		}
	}
	return false
}

// isRouted reports whether the router has already chosen a route for c. A router miss sets the not-found route.
func isRouted(c *echo.Context) bool {
	ri := c.RouteInfo()
	return ri.Method != "" || ri.Name != ""
}

// DefaultSkipper returns false which processes the middleware.
func DefaultSkipper(c *echo.Context) bool {
	return false
}

func toMiddlewareOrPanic(config echo.MiddlewareConfigurator) echo.MiddlewareFunc {
	mw, err := config.ToMiddleware()
	if err != nil {
		panic(err)
	}
	return mw
}
