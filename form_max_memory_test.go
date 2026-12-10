package echo

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func multipartRequestWithLargeFile(t *testing.T) (*http.Request, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("key", "value"); err != nil {
		t.Fatal(err)
	}
	part, err := mw.CreateFormFile("file", "big.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(bytes.Repeat([]byte("x"), 4<<20)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/", &buf)
	req.Header.Set(HeaderContentType, mw.FormDataContentType())
	// ParseMultipartForm spills the 4 MiB upload to a temporary file. These
	// tests build a Context directly, so nothing else removes it.
	t.Cleanup(func() {
		if req.MultipartForm != nil {
			_ = req.MultipartForm.RemoveAll()
		}
	})
	return req, mw.FormDataContentType()
}

func TestFormValueRespectsFormParseMaxMemory(t *testing.T) {
	e := NewWithConfig(Config{FormParseMaxMemory: 1024})
	req, _ := multipartRequestWithLargeFile(t)
	c := e.NewContext(req, httptest.NewRecorder())

	if got := c.FormValue("key"); got != "value" {
		t.Fatalf("FormValue = %q, want value", got)
	}
	if req.MultipartForm == nil || len(req.MultipartForm.File["file"]) == 0 {
		t.Fatal("multipart form was not parsed")
	}
	f, err := req.MultipartForm.File["file"][0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := f.(*os.File); !ok {
		t.Fatalf("uploaded file buffered in memory (%T), want *os.File", f)
	}
}

func TestFormFileRespectsFormParseMaxMemory(t *testing.T) {
	e := NewWithConfig(Config{FormParseMaxMemory: 1024})
	req, _ := multipartRequestWithLargeFile(t)
	c := e.NewContext(req, httptest.NewRecorder())

	fh, err := c.FormFile("file")
	if err != nil {
		t.Fatal(err)
	}
	f, err := fh.Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := f.(*os.File); !ok {
		t.Fatalf("uploaded file buffered in memory (%T), want *os.File", f)
	}
}

func TestFormValueHandlesMixedCaseMultipartContentType(t *testing.T) {
	e := NewWithConfig(Config{FormParseMaxMemory: 1024})
	req, contentType := multipartRequestWithLargeFile(t)
	// RFC 2045 media types are case-insensitive and mime.ParseMediaType
	// normalises them; a raw prefix match used to miss this header.
	req.Header.Set(HeaderContentType, strings.Replace(contentType, "multipart/form-data", "Multipart/Form-Data", 1))
	c := e.NewContext(req, httptest.NewRecorder())

	if got := c.FormValue("key"); got != "value" {
		t.Fatalf("FormValue = %q, want value", got)
	}
	if req.MultipartForm == nil || len(req.MultipartForm.File["file"]) == 0 {
		t.Fatal("multipart form was not parsed")
	}
	f, err := req.MultipartForm.File["file"][0].Open()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, ok := f.(*os.File); !ok {
		t.Fatalf("uploaded file buffered in memory (%T), want *os.File", f)
	}
}

func TestFormValueKeepsParsedValuesWhenParsingFails(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/?key=value&bad=%zz", nil)
	c := e.NewContext(req, httptest.NewRecorder())

	values, err := c.FormValues()
	if err == nil {
		t.Fatal("FormValues: expected the invalid escape to be reported")
	}
	if got := values.Get("key"); got != "value" {
		t.Fatalf("FormValues lost the parsed value: key = %q, want value", got)
	}
	if got := c.FormValue("key"); got != "value" {
		t.Fatalf("FormValue = %q, want value", got)
	}
}
