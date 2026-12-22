// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestContextJSONSerializerPanic(t *testing.T) {
	failure := errors.New("serializer panic")

	t.Run("allows a plain text error response", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(*Context) error {
			panic(failure)
		}}
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		require.PanicsWithValue(t, failure, func() { _ = c.JSON(http.StatusCreated, nil) })
		require.NoError(t, c.String(http.StatusInternalServerError, "failed"))
		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Result().Header.Get(HeaderContentType))
	})

	t.Run("restores the previous header before writing", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			c.Response().Header().Set(HeaderContentType, MIMEApplicationJSON)
			panic(failure)
		}}
		rec := httptest.NewRecorder()
		rec.Header().Set(HeaderContentType, MIMETextPlainCharsetUTF8)
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		require.PanicsWithValue(t, failure, func() { _ = c.JSONPretty(http.StatusOK, nil, "  ") })
		assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Header().Get(HeaderContentType))
	})

	t.Run("keeps the committed header", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			c.Response().WriteHeader(http.StatusCreated)
			panic(failure)
		}}
		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		require.PanicsWithValue(t, failure, func() { _ = c.JSON(http.StatusOK, nil) })
		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
	})
}

func TestEmptyInnerJSONLeavesStatusToOuterSerializer(t *testing.T) {
	for _, outer := range []string{"JSON", "JSONP"} {
		t.Run(outer, func(t *testing.T) {
			e := New()
			var nested bool
			e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
				if nested {
					return nil
				}
				nested = true
				if err := c.JSONPretty(http.StatusAccepted, nil, "  "); err != nil {
					return err
				}
				return errors.New("outer serialization failed")
			}}
			e.HTTPErrorHandler = func(c *Context, err error) {
				assert.EqualError(t, err, "outer serialization failed")
				assert.NoError(t, c.String(http.StatusInternalServerError, "serialization failed"))
			}
			e.GET("/", func(c *Context) error {
				if outer == "JSONP" {
					return c.JSONP(http.StatusCreated, "callback", nil)
				}
				return c.JSON(http.StatusCreated, nil)
			})
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			assert.Equal(t, http.StatusInternalServerError, rec.Code)
			assert.Equal(t, "serialization failed", rec.Body.String())
		})
	}
}

func TestContextJSONRestoresContentTypeOnSerializationError(t *testing.T) {
	t.Run("deletes unset content-type so error handler sets its own", func(t *testing.T) {
		e := New()
		e.HTTPErrorHandler = func(c *Context, _ error) {
			assert.NoError(t, c.String(http.StatusInternalServerError, "serialization failed"))
		}
		e.GET("/", func(c *Context) error {
			return c.JSON(http.StatusOK, make(chan bool))
		})

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, "serialization failed", rec.Body.String())
	})

	t.Run("restores pre-existing content-type on uncommitted error", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			c.Response().Header().Set(HeaderContentType, MIMEApplicationJSON)
			return errors.New("cannot serialize")
		}}

		rec := httptest.NewRecorder()
		rec.Header().Set(HeaderContentType, MIMETextPlainCharsetUTF8)
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		err := c.JSON(http.StatusCreated, nil)
		require.EqualError(t, err, "cannot serialize")
		assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Header().Get(HeaderContentType))
	})

	t.Run("restores content-type on nested json call error", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			if c.dswInUse {
				// Re-entrant call via inner serializer fails without writing.
				return errors.New("inner failed")
			}
			return nil
		}}

		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
		c.dswInUse = true
		err := c.JSON(http.StatusOK, nil)
		require.EqualError(t, err, "inner failed")
		assert.Empty(t, rec.Header().Get(HeaderContentType))
	})

	t.Run("keeps content-type when error happens after write", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			_, err := c.Response().Write([]byte(`{"partial":`))
			require.NoError(t, err)
			return errors.New("write interrupted")
		}}

		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		err := c.JSON(http.StatusCreated, nil)
		require.EqualError(t, err, "write interrupted")
		assert.Equal(t, http.StatusCreated, rec.Code)
		assert.Equal(t, MIMEApplicationJSON, rec.Header().Get(HeaderContentType))
	})

	t.Run("commits status and content-type when serializer succeeds without writing", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(*Context) error { return nil }}
		e.GET("/", func(c *Context) error { return c.JSON(http.StatusNoContent, nil) })
		e.GET("/pretty", func(c *Context) error { return c.JSONPretty(http.StatusAccepted, nil, "  ") })

		for path, status := range map[string]int{"/": http.StatusNoContent, "/pretty": http.StatusAccepted} {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))

			assert.Equal(t, status, rec.Code, path)
			assert.Equal(t, MIMEApplicationJSON, rec.Result().Header.Get(HeaderContentType))
			assert.Empty(t, rec.Body.String())
		}
	})

	t.Run("preserves a status written by the serializer", func(t *testing.T) {
		e := New()
		e.JSONSerializer = jsonpTestSerializer{serialize: func(c *Context) error {
			c.Response().WriteHeader(http.StatusAccepted)
			return nil
		}}

		rec := httptest.NewRecorder()
		c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)

		require.NoError(t, c.JSON(http.StatusCreated, nil))
		assert.Equal(t, http.StatusAccepted, rec.Code)
	})

	t.Run("restores content-type on JSONPretty serialization error", func(t *testing.T) {
		e := New()
		e.HTTPErrorHandler = func(c *Context, _ error) {
			assert.NoError(t, c.String(http.StatusInternalServerError, "pretty failed"))
		}
		e.GET("/", func(c *Context) error {
			return c.JSONPretty(http.StatusOK, make(chan bool), "  ")
		})

		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

		assert.Equal(t, http.StatusInternalServerError, rec.Code)
		assert.Equal(t, MIMETextPlainCharsetUTF8, rec.Header().Get(HeaderContentType))
		assert.Equal(t, "pretty failed", rec.Body.String())
	})
}
