// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// A Flush commits the response for GET, so a later error must not replace the
// status. Automatic HEAD handling has to commit on Flush the same way.
func TestRouterAutoHandleHEAD_FlushCommitsResponse(t *testing.T) {
	for _, tc := range []struct {
		name    string
		handler HandlerFunc
	}{
		{
			name: "handler returns error after flush",
			handler: func(c *Context) error {
				c.Response().(http.Flusher).Flush()
				return ErrForbidden
			},
		},
		{
			name: "handler writes body after flush and returns error",
			handler: func(c *Context) error {
				c.Response().(http.Flusher).Flush()
				_, _ = io.WriteString(c.Response(), "streamed")
				return ErrForbidden
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
			e.GET("/", tc.handler)
			srv := httptest.NewServer(e)
			defer srv.Close()

			results := map[string]string{}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequest(method, srv.URL+"/", nil)
				require.NoError(t, err)
				res, err := srv.Client().Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				results[method] = http.StatusText(res.StatusCode)
				if method == http.MethodHead {
					require.Empty(t, body)
				}
			}
			require.Equal(t, results[http.MethodGet], results[http.MethodHead])
			require.Equal(t, "OK", results[http.MethodGet])
		})
	}
}

func TestRouterAutoHandleHEAD_FlushKeepsContentLengthOmitted(t *testing.T) {
	e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
	e.GET("/", func(c *Context) error {
		c.Response().(http.Flusher).Flush()
		return nil
	})
	srv := httptest.NewServer(e)
	defer srv.Close()

	req, err := http.NewRequest(http.MethodHead, srv.URL+"/", nil)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Empty(t, res.Header.Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_MiddlewareErrorAfterFlush(t *testing.T) {
	e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			if err := next(c); err != nil {
				return err
			}
			return ErrForbidden
		}
	})
	e.GET("/", func(c *Context) error {
		c.Response().(http.Flusher).Flush()
		return nil
	})
	srv := httptest.NewServer(e)
	defer srv.Close()

	codes := map[string]int{}
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, err := http.NewRequest(method, srv.URL+"/", nil)
		require.NoError(t, err)
		res, err := srv.Client().Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		codes[method] = res.StatusCode
	}
	require.Equal(t, http.StatusOK, codes[http.MethodGet])
	require.Equal(t, codes[http.MethodGet], codes[http.MethodHead])
}
