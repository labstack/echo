// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo_test

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/labstack/echo/v5/middleware"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newFormMemoryCaseInsensitiveRequest(t *testing.T) *http.Request {
	t.Helper()

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("name", "hello"))
	require.NoError(t, w.WriteField("method", "PUT"))
	fw, err := w.CreateFormFile("file", "small.txt")
	require.NoError(t, err)
	_, err = fw.Write([]byte("file-data"))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/", &body)
	// Deliberately mixed case: media types are case-insensitive.
	req.Header.Set(echo.HeaderContentType, "Multipart/Form-Data; boundary="+w.Boundary())
	return req
}

func cleanupFormMemoryRequest(t *testing.T, c *echo.Context) {
	t.Helper()
	if c.Request().MultipartForm != nil {
		require.NoError(t, c.Request().MultipartForm.RemoveAll())
	}
}

func TestFormHelpersMultipartCaseInsensitive(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	t.Run("FormValues", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		values, err := c.FormValues()
		require.NoError(t, err)
		assert.Equal(t, "hello", values.Get("name"))
	})

	t.Run("FormValue", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		assert.Equal(t, "hello", c.FormValue("name"))
	})

	t.Run("FormValueOr", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		assert.Equal(t, "hello", c.FormValueOr("name", "fallback"))
	})

	t.Run("FormFile", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		fh, err := c.FormFile("file")
		require.NoError(t, err)
		assert.Equal(t, "small.txt", fh.Filename)
		assert.Equal(t, int64(len("file-data")), fh.Size)
	})

	t.Run("FormFieldBinder.String", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		var name string
		echo.FormFieldBinder(c).String("name", &name)
		assert.Equal(t, "hello", name)
	})

	t.Run("MethodFromForm", func(t *testing.T) {
		c := e.NewContext(newFormMemoryCaseInsensitiveRequest(t), httptest.NewRecorder())
		defer cleanupFormMemoryRequest(t, c)

		assert.Equal(t, "PUT", middleware.MethodFromForm("method")(c))
	})
}

func TestFormValueURLEncodedStillWorks(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("name=hello"))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	c := e.NewContext(req, httptest.NewRecorder())

	assert.Equal(t, "hello", c.FormValue("name"))
}

func TestFormValueParseErrorBestEffort(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	t.Run("query survives malformed multipart body", func(t *testing.T) {
		// Scenario B: valid URL query, malformed multipart body.
		req := httptest.NewRequest(http.MethodPost, "/submit?name=Ernest",
			strings.NewReader("This is not a valid multipart body"))
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
		c := e.NewContext(req, httptest.NewRecorder())

		values, err := c.FormValues()
		require.Error(t, err)

		// FormValue must do best-effort lookup: query param should survive
		// when net/http populated r.Form before the multipart body failed.
		assert.Equal(t, "Ernest", c.FormValue("name"))
		_ = values
	})

	t.Run("malformed everything returns empty and error", func(t *testing.T) {
		// Scenario C: no query, malformed multipart body.
		req := httptest.NewRequest(http.MethodPost, "/submit",
			strings.NewReader("Definitely not multipart"))
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
		c := e.NewContext(req, httptest.NewRecorder())

		assert.Equal(t, "", c.FormValue("name"))

		_, err := c.FormValues()
		require.Error(t, err)
	})
}

func TestMultipartFormParseError(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("name", "hello"))
	require.NoError(t, w.Close())

	// Content-Type boundary does not match the body boundary -> parse error.
	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
	c := e.NewContext(req, httptest.NewRecorder())

	_, err := c.MultipartForm()
	require.Error(t, err)
}
