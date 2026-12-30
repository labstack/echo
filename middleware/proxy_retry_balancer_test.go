package middleware

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProxyRetryPreservesBalancerBody(t *testing.T) {
	for _, replaceRequest := range []bool{false, true} {
		for _, failGetBody := range []bool{false, true} {
			name := "same request"
			if replaceRequest {
				name = "replacement request"
			}
			if failGetBody {
				name += "/GetBody error"
			}
			t.Run(name, func(t *testing.T) {
				e := echo.New()
				target, err := url.Parse("http://upstream.example.test")
				require.NoError(t, err)
				original := &proxyBodyCloseCounter{Reader: strings.NewReader("original payload")}
				fresh := &proxyBodyCloseCounter{Reader: strings.NewReader("balancer payload")}
				req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", nil)
				req.Body = original
				req.ContentLength = int64(len("original payload"))
				attempts, selections, getBodyCalls := 0, 0, 0
				balancer := &proxyBodyReplacingBalancer{
					ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
					beforeNext: func(c *echo.Context) {
						selections++
						if selections != 2 {
							return
						}
						r := c.Request()
						if replaceRequest {
							r = r.Clone(r.Context())
						}
						r.Body = fresh
						r.ContentLength = int64(len("balancer payload"))
						r.GetBody = func() (io.ReadCloser, error) {
							getBodyCalls++
							if failGetBody {
								return nil, errors.New("fresh body does not need reopening")
							}
							return io.NopCloser(strings.NewReader("unused replay")), nil
						}
						c.SetRequest(r)
					},
				}
				transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
					defer func() { _ = r.Body.Close() }()
					attempts++
					b, readErr := io.ReadAll(r.Body)
					require.NoError(t, readErr)
					if attempts == 1 {
						require.Equal(t, "original payload", string(b))
						return nil, errors.New("temporary transport failure")
					}
					assert.Equal(t, "balancer payload", string(b))
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
				})
				handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })
				err = handler(e.NewContext(req, httptest.NewRecorder()))
				assert.NoError(t, err)
				assert.Equal(t, 2, attempts)
				assert.Zero(t, getBodyCalls, "a new body supplied by the balancer must be forwarded as supplied")
				// The HTTP server owns the incoming body. Older ReverseProxy versions leave it for the server to close.
				assert.LessOrEqual(t, original.closes, 1)
				assert.Equal(t, 1, fresh.closes)
			})
		}
	}
}

func TestProxyRetryReplaysClonedRequestBody(t *testing.T) {
	for _, tc := range []struct {
		name        string
		retainFirst bool
	}{
		{name: "clone current request"},
		{name: "clone retained request", retainFirst: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			target, err := url.Parse("http://upstream.example.test")
			require.NoError(t, err)
			original := &proxyBodyCloseCounter{Reader: strings.NewReader("payload")}
			bodies := []*proxyBodyCloseCounter{original}
			req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", nil)
			// Non-comparable implementations are valid io.ReadClosers too.
			req.Body = proxyUncomparableBody{ReadCloser: original}
			req.ContentLength = int64(len("payload"))
			req.GetBody = func() (io.ReadCloser, error) {
				body := &proxyBodyCloseCounter{Reader: strings.NewReader("payload")}
				bodies = append(bodies, body)
				return proxyUncomparableBody{ReadCloser: body}, nil
			}
			attempts := 0
			var first *http.Request
			balancer := &proxyBodyReplacingBalancer{
				ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
				beforeNext: func(c *echo.Context) {
					r := c.Request()
					if first == nil {
						first = r
					}
					if tc.retainFirst {
						r = first
					}
					c.SetRequest(r.Clone(context.WithValue(r.Context(), testContextKey("attempt"), attempts)))
				},
			}
			transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				attempts++
				b, readErr := io.ReadAll(r.Body)
				require.NoError(t, readErr)
				require.Equal(t, "payload", string(b), "attempt %d", attempts)
				if attempts < 3 {
					return nil, errors.New("temporary transport failure")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok"))}, nil
			})
			handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 2, Transport: transport})(func(*echo.Context) error { return nil })
			require.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
			require.Equal(t, 3, attempts)
			require.Len(t, bodies, 3)
			require.LessOrEqual(t, original.closes, 1)
			for _, body := range bodies[1:] {
				require.Equal(t, 1, body.closes)
			}
		})
	}
}

func TestProxyRetryDoesNotReopenBalancerBody(t *testing.T) {
	e := echo.New()
	target, err := url.Parse("http://upstream.example.test")
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", strings.NewReader("request"))
	replacements := &proxyBodyCloseCounter{Reader: strings.NewReader("replacement")}
	getBodyCalls := 0
	req.GetBody = func() (io.ReadCloser, error) {
		getBodyCalls++
		return nil, errors.New("callback belongs to the input body")
	}
	attempts := 0
	balancer := &proxyBodyReplacingBalancer{
		ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
		beforeNext: func(c *echo.Context) {
			if attempts == 0 {
				replacement := c.Request().Clone(c.Request().Context())
				replacement.Body = replacements
				replacement.ContentLength = int64(replacements.Len())
				c.SetRequest(replacement)
			}
		},
	}
	transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		attempts++
		if attempts == 1 {
			payload, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			require.Equal(t, "replacement", string(payload))
			return nil, errors.New("temporary transport failure")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })

	assert.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
	assert.Equal(t, 2, attempts)
	assert.Zero(t, getBodyCalls)
	assert.Equal(t, 1, replacements.closes)
}

func TestProxyRetryDoesNotReopenZeroLengthBody(t *testing.T) {
	e := echo.New()
	target, err := url.Parse("http://upstream.example.test")
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", nil)
	req.Body = io.NopCloser(strings.NewReader(""))
	getBodyCalls := 0
	req.GetBody = func() (io.ReadCloser, error) {
		getBodyCalls++
		return nil, errors.New("empty body does not need reopening")
	}
	attempts := 0
	transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
		attempts++
		require.True(t, r.Body == nil || r.Body == http.NoBody)
		if attempts == 1 {
			return nil, errors.New("temporary transport failure")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	balancer := NewRoundRobinBalancer([]*ProxyTarget{{URL: target}})
	handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })

	assert.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
	assert.Equal(t, 2, attempts)
	assert.Zero(t, getBodyCalls)
}

func TestProxyRetryHonorsBalancerReplayOptOut(t *testing.T) {
	e := echo.New()
	target, err := url.Parse("http://upstream.example.test")
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", strings.NewReader("payload"))
	getBodyCalls := 0
	req.GetBody = func() (io.ReadCloser, error) {
		getBodyCalls++
		return io.NopCloser(strings.NewReader("payload")), nil
	}
	var payloads []string
	balancer := &proxyBodyReplacingBalancer{
		ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
		beforeNext: func(c *echo.Context) {
			if len(payloads) == 1 {
				next := c.Request().Clone(c.Request().Context())
				next.GetBody = nil
				c.SetRequest(next)
			}
		},
	}
	transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		payload, readErr := io.ReadAll(r.Body)
		require.NoError(t, readErr)
		payloads = append(payloads, string(payload))
		if len(payloads) == 1 {
			return nil, errors.New("temporary transport failure")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })

	require.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
	assert.Equal(t, []string{"payload", ""}, payloads)
	assert.Zero(t, getBodyCalls)
}

func TestProxyRetryUsesCurrentGetBody(t *testing.T) {
	replayDenied := errors.New("fallback refused body replay")
	for _, tc := range []struct {
		name     string
		original bool
		bodyErr  error
	}{
		{name: "replacement callback", original: true},
		{name: "replacement refuses replay", original: true, bodyErr: replayDenied},
		{name: "callback set on retry"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			target, err := url.Parse("http://upstream.example.test")
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", strings.NewReader("original"))
			var originalCalls, currentCalls int
			if tc.original {
				req.GetBody = func() (io.ReadCloser, error) {
					originalCalls++
					return io.NopCloser(strings.NewReader("original")), nil
				}
			}
			var payloads []string
			balancer := &proxyBodyReplacingBalancer{
				ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
				beforeNext: func(c *echo.Context) {
					if len(payloads) == 1 {
						next := c.Request().Clone(c.Request().Context())
						next.GetBody = func() (io.ReadCloser, error) {
							currentCalls++
							if tc.bodyErr != nil {
								return nil, tc.bodyErr
							}
							return io.NopCloser(strings.NewReader("fallback")), nil
						}
						c.SetRequest(next)
					}
				},
			}
			transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
				defer func() { _ = r.Body.Close() }()
				payload, readErr := io.ReadAll(r.Body)
				require.NoError(t, readErr)
				payloads = append(payloads, string(payload))
				if len(payloads) == 1 {
					return nil, errors.New("temporary transport failure")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})
			handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })
			err = handler(e.NewContext(req, httptest.NewRecorder()))
			if tc.bodyErr != nil {
				assert.ErrorIs(t, err, tc.bodyErr)
				assert.Equal(t, []string{"original"}, payloads)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, []string{"original", "fallback"}, payloads)
			}
			assert.Zero(t, originalCalls)
			assert.Equal(t, 1, currentCalls)
		})
	}
}

func TestProxyRetryKeepsOmittedBalancerBody(t *testing.T) {
	for _, tc := range []struct {
		name   string
		length int64
		want   string
	}{
		{name: "send on retry", length: int64(len("replacement")), want: "replacement"},
		{name: "omit on all attempts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := echo.New()
			target, err := url.Parse("http://upstream.example.test")
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", nil)
			body := &proxyBodyCloseCounter{Reader: strings.NewReader("replacement")}
			attempts := 0
			balancer := &proxyBodyReplacingBalancer{
				ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
				beforeNext: func(c *echo.Context) {
					if attempts == 0 {
						c.Request().Body = body
						return
					}
					assert.Zero(t, body.closes, "a body omitted on the previous attempt is still available")
					c.Request().ContentLength = tc.length
				},
			}
			transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
				attempts++
				if attempts == 1 {
					require.Nil(t, r.Body)
					return nil, errors.New("temporary transport failure")
				}
				var actual string
				if r.Body != nil {
					defer func() { _ = r.Body.Close() }()
					payload, readErr := io.ReadAll(r.Body)
					require.NoError(t, readErr)
					actual = string(payload)
				}
				assert.Equal(t, tc.want, actual)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})
			handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 1, Transport: transport})(func(*echo.Context) error { return nil })

			require.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
			assert.Equal(t, 2, attempts)
			assert.Equal(t, 1, body.closes)
		})
	}
}

func TestProxyRetryRetainsBalancerBodyWrapper(t *testing.T) {
	e := echo.New()
	target, err := url.Parse("http://upstream.example.test")
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "http://proxy.example.test/", nil)
	body := &proxyBodyCloseCounter{Reader: strings.NewReader("replacement")}
	attempts := 0
	var forwarded *proxyRetryBody
	balancer := &proxyBodyReplacingBalancer{
		ProxyBalancer: NewRoundRobinBalancer([]*ProxyTarget{{URL: target}}),
		beforeNext: func(c *echo.Context) {
			if attempts == 0 {
				c.Request().Body = body
				c.Request().ContentLength = int64(body.Len())
			}
		},
	}
	transport := proxyRetryBodyTransport(func(r *http.Request) (*http.Response, error) {
		defer func() { _ = r.Body.Close() }()
		attempts++
		current, ok := req.Body.(*proxyRetryBody)
		require.True(t, ok)
		if attempts == 1 {
			forwarded = current
		} else {
			assert.Same(t, forwarded, current)
		}
		_, readErr := io.Copy(io.Discard, r.Body)
		require.NoError(t, readErr)
		if attempts < 3 {
			return nil, errors.New("temporary transport failure")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
	})
	handler := ProxyWithConfig(ProxyConfig{Balancer: balancer, RetryCount: 2, Transport: transport})(func(*echo.Context) error { return nil })

	require.NoError(t, handler(e.NewContext(req, httptest.NewRecorder())))
	assert.Equal(t, 3, attempts)
	assert.Equal(t, 1, body.closes)
}

type proxyBodyCloseCounter struct {
	*strings.Reader
	closes int
}

func (b *proxyBodyCloseCounter) Close() error {
	b.closes++
	return nil
}

type proxyUncomparableBody struct {
	io.ReadCloser
	_ []byte
}

type proxyBodyReplacingBalancer struct {
	ProxyBalancer
	beforeNext func(*echo.Context)
}

func (b *proxyBodyReplacingBalancer) Next(c *echo.Context) (*ProxyTarget, error) {
	b.beforeNext(c)
	return b.ProxyBalancer.Next(c)
}
