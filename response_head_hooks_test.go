// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

type headHeaderBuffer struct {
	*httptest.ResponseRecorder
	dst http.ResponseWriter
}

func (w *headHeaderBuffer) Unwrap() http.ResponseWriter { return w.dst }

func TestRouterAutoHandleHEAD_BufferedHeaders(t *testing.T) {
	e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf := &headHeaderBuffer{httptest.NewRecorder(), c.Response()}
			c.SetResponse(buf)
			err := next(c)
			c.SetResponse(buf.dst)
			if err != nil {
				return err
			}
			switch c.Request().URL.Path {
			case "/discard":
				return ErrBadRequest
			case "/handle":
				e.HTTPErrorHandler(c, ErrBadRequest)
				return nil
			}
			maps.Copy(buf.dst.Header(), buf.Header())
			c.orgResponse.Before(func() { buf.dst.Header().Del(HeaderContentLength) })
			buf.dst.WriteHeader(buf.Code)
			return nil
		}
	})
	e.GET("/:path", func(c *Context) error {
		c.Response().Header().Set(HeaderContentLength, "100")
		_, err := io.WriteString(c.Response(), "hello")
		return err
	})

	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, "/forward", nil))
	require.Equal(t, http.StatusOK, rec.Code)
	require.Equal(t, "5", rec.Result().Header.Get(HeaderContentLength))
	require.Equal(t, "text/plain; charset=utf-8", rec.Result().Header.Get(HeaderContentType))

	for _, path := range []string{"/discard", "/handle"} {
		rec = httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, path, nil))
		require.Equal(t, http.StatusBadRequest, rec.Code, path)
		require.NotContains(t, rec.Result().Header, HeaderContentLength, path)
		require.NotContains(t, rec.Result().Header, HeaderContentType, path)
	}
}

func TestRouterAutoHandleHEAD_BeforeSniffContentType(t *testing.T) {
	for _, tc := range []struct {
		name         string
		hook         func(*Response)
		wantType     string
		wantEncoding string
		wantStatus   int
	}{
		{name: "conditional default", hook: func(r *Response) {
			if r.Header().Get(HeaderContentType) == "" {
				r.Header().Set(HeaderContentType, "application/custom")
			}
		}, wantType: "application/custom"},
		{name: "unconditional override", hook: func(r *Response) { r.Header().Set(HeaderContentType, "application/custom") }, wantType: "application/custom"},
		{name: "suppression", hook: func(r *Response) { r.Header()[HeaderContentType] = nil }},
		{name: "encoding", hook: func(r *Response) { r.Header().Set(HeaderContentEncoding, "gzip") }, wantEncoding: "gzip"},
		{name: "no type change", hook: func(r *Response) { r.Header().Set("X-Hook", "ran") }, wantType: "text/html; charset=utf-8"},
		{name: "bodyless status", hook: func(r *Response) { r.Status = http.StatusNoContent }, wantStatus: http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
			calls := 0
			e.GET("/", func(c *Context) error {
				res, err := UnwrapResponse(c.Response())
				if err != nil {
					return err
				}
				res.Before(func() { calls++; tc.hook(res) })
				_, err = io.WriteString(c.Response(), "<html>hello</html>")
				return err
			})
			server := httptest.NewServer(e)
			defer server.Close()
			client := server.Client()
			client.Transport.(*http.Transport).DisableCompression = true
			for i, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequest(method, server.URL, nil)
				require.NoError(t, err)
				res, err := client.Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(res.Body)
				require.NoError(t, err)
				require.NoError(t, res.Body.Close())
				require.Equal(t, tc.wantType, res.Header.Get(HeaderContentType), method)
				require.Equal(t, tc.wantEncoding, res.Header.Get(HeaderContentEncoding), method)
				require.Equal(t, max(http.StatusOK, tc.wantStatus), res.StatusCode, method)
				require.Equal(t, i+1, calls, method)
				if method == http.MethodHead {
					require.Empty(t, body)
				}
			}
		})
	}
}

func TestRouterAutoHandleHEAD_BeforeContentLength(t *testing.T) {
	for _, tc := range []struct {
		name string
		hook func(http.Header)
		want string
	}{
		{"deleted", func(h http.Header) { h.Del(HeaderContentLength) }, "5"},
		{"suppressed", func(h http.Header) { h[HeaderContentLength] = nil }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
			e.GET("/", func(c *Context) error {
				res, err := UnwrapResponse(c.Response())
				if err != nil {
					return err
				}
				res.Before(func() { tc.hook(res.Header()) })
				res.Header().Set(HeaderContentLength, "100")
				return c.String(http.StatusOK, "hello")
			})
			server := httptest.NewServer(e)
			defer server.Close()
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				req, err := http.NewRequest(method, server.URL, nil)
				require.NoError(t, err)
				res, err := server.Client().Do(req)
				require.NoError(t, err)
				body, err := io.ReadAll(res.Body)
				require.NoError(t, res.Body.Close())
				require.NoError(t, err)
				require.Equal(t, tc.want, res.Header.Get(HeaderContentLength), method)
				if tc.want == "" {
					require.NotContains(t, res.Header, HeaderContentLength, method)
				}
				if method == http.MethodHead {
					require.Empty(t, body)
				} else {
					require.Equal(t, "hello", string(body))
				}
			}
		})
	}
}

func TestHeadResponseWriter_ContentLengthAfterBefore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		hook   func(*Response)
		want   string
	}{
		{"body allowed", http.StatusNoContent, func(r *Response) { r.Status = http.StatusOK }, "5"},
		{"bodyless", http.StatusOK, func(r *Response) { r.Status = http.StatusNoContent }, ""},
		{"transfer encoding", http.StatusOK, func(r *Response) { r.Header().Set("Transfer-Encoding", "chunked") }, ""},
		{"explicit length", http.StatusOK, func(r *Response) { r.Header().Set(HeaderContentLength, "42") }, "42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			res := NewResponse(rec, New().Logger)
			res.Before(func() { tc.hook(res) })
			w := &headResponseWriter{rw: res}
			w.WriteHeader(tc.status)
			_, err := io.WriteString(w, "hello")
			require.NoError(t, err)
			w.commit()
			require.Equal(t, tc.want, rec.Result().Header.Get(HeaderContentLength))
		})
	}
}

func TestRouterAutoHandleHEAD_BeforeHookOrder(t *testing.T) {
	e := NewWithConfig(Config{Router: NewRouter(RouterConfig{AutoHandleHEAD: true})})
	e.GET("/", func(c *Context) error {
		res, err := UnwrapResponse(c.Response())
		if err != nil {
			return err
		}
		res.Before(func() { res.Header().Set(HeaderContentType, "application/first") })
		res.Before(func() {
			if res.Header().Get(HeaderContentType) == "application/first" {
				res.Header().Set(HeaderContentType, "application/second")
			}
		})
		_, err = io.WriteString(c.Response(), "<html>hello</html>")
		return err
	})
	server := httptest.NewServer(e)
	defer server.Close()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		req, err := http.NewRequest(method, server.URL, nil)
		require.NoError(t, err)
		res, err := server.Client().Do(req)
		require.NoError(t, err)
		_, err = io.Copy(io.Discard, res.Body)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		require.Equal(t, "application/second", res.Header.Get(HeaderContentType), method)
	}
}
