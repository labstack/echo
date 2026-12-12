// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo_test

import (
	"bytes"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestFormValuesMalformedMultipartHeader(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	// mime.ParseMediaType returns the media type together with
	// ErrInvalidMediaParameter for a malformed parameter. FormValues must
	// still take the multipart path and surface the parse error instead of
	// silently treating the request as a plain ParseForm request.
	for _, ct := range []string{
		"multipart/form-data; boundary",
		"multipart/form-data; boundary=",
		"multipart/form-data; boundary=x; bad",
	} {
		req := httptest.NewRequest(http.MethodGet, "/?name=fromquery", nil)
		req.Header.Set(echo.HeaderContentType, ct)
		c := e.NewContext(req, httptest.NewRecorder())

		values, err := c.FormValues()
		require.Error(t, err, "Content-Type %q", ct)
		assert.Nil(t, values, "Content-Type %q", ct)
	}
}

func TestFormValuePreservesParsedURLEncodedValues(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("name=hello&bad=%zz"))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	c := e.NewContext(req, httptest.NewRecorder())

	// net/http retains the successfully parsed fields when ParseForm fails
	// on a later pair, so the best-effort lookup must still find "hello".
	assert.Equal(t, "hello", c.FormValue("name"))
}

func TestFormValueFirstLookupAndRepeatedLookupAfterFailure(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	// FormValue is the first lookup (no prior FormValues call), then repeated
	// after the failed parse: same answer both times, no panic.
	req := httptest.NewRequest(http.MethodPost, "/submit?name=Ernest",
		strings.NewReader("This is not a valid multipart body"))
	req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
	c := e.NewContext(req, httptest.NewRecorder())

	assert.Equal(t, "Ernest", c.FormValue("name"))
	assert.Equal(t, "Ernest", c.FormValue("name"))

	_, err := c.FormValues()
	require.Error(t, err)
}

func TestFormValueAfterParseFormDoesNotConsumeMultipartBody(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("name", "frombody"))
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/submit?name=fromquery", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	// Simulate earlier middleware initializing form state from the query
	// without reading the multipart body.
	_ = req.ParseForm()
	require.NotNil(t, req.Form)

	c := e.NewContext(req, httptest.NewRecorder())
	assert.Equal(t, "fromquery", c.FormValue("name"))
	// net/http Request.FormValue semantics: an already-initialized Form is
	// reused, so the multipart body must not be consumed/spooled here.
	assert.Nil(t, req.MultipartForm)
}

func TestFormFieldBinderPreservesParsedValuesOnParseError(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	t.Run("ValueFunc keeps query value on malformed multipart body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/?name=fromquery",
			strings.NewReader("not multipart"))
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
		c := e.NewContext(req, httptest.NewRecorder())

		var name string
		echo.FormFieldBinder(c).String("name", &name)
		assert.Equal(t, "fromquery", name)
	})

	t.Run("ValuesFunc keeps repeated query values on malformed multipart body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/?name=A&name=B",
			strings.NewReader("not multipart"))
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
		c := e.NewContext(req, httptest.NewRecorder())

		var names []string
		echo.FormFieldBinder(c).Strings("name", &names)
		assert.Equal(t, []string{"A", "B"}, names)
	})
}

func TestFormFileMissingReturnsErrMissingFile(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("name", "hello"))
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	c := e.NewContext(req, httptest.NewRecorder())
	defer cleanupFormMemoryRequest(t, c)

	_, err := c.FormFile("nope")
	require.Error(t, err)
	assert.True(t, errors.Is(err, http.ErrMissingFile), "expected http.ErrMissingFile, got %v", err)
}

func TestFormFileParseError(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("not multipart"))
	req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=wrong")
	c := e.NewContext(req, httptest.NewRecorder())

	_, err := c.FormFile("file")
	require.Error(t, err)
}

func TestMultipartFormNotMultipartStillParsesForm(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})
	req := httptest.NewRequest(http.MethodPost, "/?q=1", strings.NewReader("name=hello"))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationForm)
	c := e.NewContext(req, httptest.NewRecorder())

	// Mirroring http.Request.ParseMultipartForm: the url-encoded form is
	// parsed into Request.Form even though ErrNotMultipart is reported.
	_, err := c.MultipartForm()
	require.Error(t, err)
	assert.True(t, errors.Is(err, http.ErrNotMultipart), "expected ErrNotMultipart, got %v", err)
	assert.Equal(t, "hello", req.Form.Get("name"))
	assert.Equal(t, "1", req.Form.Get("q"))
}

func TestMultipartFormRepeatedCall(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("name", "hello"))
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	c := e.NewContext(req, httptest.NewRecorder())
	defer cleanupFormMemoryRequest(t, c)

	mf1, err := c.MultipartForm()
	require.NoError(t, err)
	mf2, err := c.MultipartForm()
	require.NoError(t, err)
	assert.Same(t, mf1, mf2)
}

// newFormMemoryLargeUploadRequest builds a multipart request with a small
// text field and a 4 MiB file upload, so a FormParseMaxMemory below the
// upload size must spill the file part to disk (see PR #3264).
func newFormMemoryLargeUploadRequest(t *testing.T) *http.Request {
	t.Helper()

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("key", "value"))
	fw, err := w.CreateFormFile("file", "big.bin")
	require.NoError(t, err)
	_, err = fw.Write(bytes.Repeat([]byte("x"), 4<<20))
	require.NoError(t, err)
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	t.Cleanup(func() {
		if req.MultipartForm != nil {
			_ = req.MultipartForm.RemoveAll()
		}
	})
	return req
}

func assertSpilledToDisk(t *testing.T, fh *multipart.FileHeader) {
	t.Helper()
	f, err := fh.Open()
	require.NoError(t, err)
	defer f.Close()
	_, isOSFile := f.(*os.File)
	assert.True(t, isOSFile, "uploaded file buffered in memory (%T), want *os.File (disk spill)", f)
}

func TestFormValueRespectsFormParseMaxMemoryLargeUpload(t *testing.T) {
	// 1 KiB limit vs 4 MiB upload: honoring the configured limit spills the
	// file to disk, while net/http's 32 MiB default would keep it in RAM.
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1024})
	req := newFormMemoryLargeUploadRequest(t)
	c := e.NewContext(req, httptest.NewRecorder())

	assert.Equal(t, "value", c.FormValue("key"))
	require.NotNil(t, req.MultipartForm)
	require.NotEmpty(t, req.MultipartForm.File["file"])
	assertSpilledToDisk(t, req.MultipartForm.File["file"][0])
}

func TestFormFileRespectsFormParseMaxMemoryLargeUpload(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1024})
	req := newFormMemoryLargeUploadRequest(t)
	c := e.NewContext(req, httptest.NewRecorder())

	fh, err := c.FormFile("file")
	require.NoError(t, err)
	assert.Equal(t, int64(4<<20), fh.Size)
	assertSpilledToDisk(t, fh)
}

func TestFormFieldBinderReusesInitializedForm(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("id", "frombody"))
	require.NoError(t, w.Close())

	req := httptest.NewRequest(http.MethodPost, "/?id=5", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	// Earlier ParseForm filled Request.Form from the query only. Like
	// Context.FormValue, the binder must reuse that cached form instead
	// of consuming/spooling the multipart body.
	_ = req.ParseForm()

	c := e.NewContext(req, httptest.NewRecorder())
	var id string
	echo.FormFieldBinder(c).String("id", &id)
	assert.Equal(t, "5", id)
	assert.Nil(t, req.MultipartForm)
}

func TestFormFieldBinderTruncatedMultipartKeepsQueryValues(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	require.NoError(t, w.WriteField("id", "frombody"))
	require.NoError(t, w.Close())
	body.Truncate(body.Len() / 2) // truncated multipart body

	req := httptest.NewRequest(http.MethodPost, "/?id=5", &body)
	req.Header.Set(echo.HeaderContentType, w.FormDataContentType())
	c := e.NewContext(req, httptest.NewRecorder())

	var id string
	echo.FormFieldBinder(c).String("id", &id)
	assert.Equal(t, "5", id)
}

func TestFormValuesDuplicateParamsRouting(t *testing.T) {
	e := echo.NewWithConfig(echo.Config{FormParseMaxMemory: 1 << 20})

	t.Run("POST conflicting duplicate parameters return error", func(t *testing.T) {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		require.NoError(t, w.WriteField("name", "Ernest"))
		require.NoError(t, w.Close())

		req := httptest.NewRequest(http.MethodPost, "/?name=fromquery", &body)
		// Conflicting duplicate parameters ("a=1; a=2") are rejected by
		// mime.ParseMediaType (empty media type) and by ParseMultipartForm.
		// Routing is on the media-type token, so the error must surface
		// instead of silently falling through to ParseForm, while the
		// best-effort FormValue lookup keeps the query value.
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary="+w.Boundary()+"; a=1; a=2")
		c := e.NewContext(req, httptest.NewRecorder())

		values, err := c.FormValues()
		require.Error(t, err)
		assert.Nil(t, values)
		assert.Equal(t, "fromquery", c.FormValue("name"))
	})

	t.Run("POST equal duplicate parameters are parsed", func(t *testing.T) {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		require.NoError(t, w.WriteField("name", "Ernest"))
		require.NoError(t, w.Close())

		req := httptest.NewRequest(http.MethodPost, "/", &body)
		// Equal-value duplicate parameters ("a=1; a=1") are accepted by
		// mime.ParseMediaType and net/http, so the body field is returned.
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary="+w.Boundary()+"; a=1; a=1")
		c := e.NewContext(req, httptest.NewRecorder())

		values, err := c.FormValues()
		require.NoError(t, err)
		assert.Equal(t, "Ernest", values.Get("name"))
		assert.Equal(t, "Ernest", c.FormValue("name"))
	})

	t.Run("GET returns parse error", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?name=fromquery", nil)
		req.Header.Set(echo.HeaderContentType, "multipart/form-data; boundary=X; a=1; a=2")
		c := e.NewContext(req, httptest.NewRecorder())

		values, err := c.FormValues()
		require.Error(t, err)
		assert.Nil(t, values)
	})
}
