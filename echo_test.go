// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: © 2015 LabStack LLC and Echo contributors

package echo

import (
	"bytes"
	stdContext "context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type user struct {
	ID   int    `json:"id" xml:"id" form:"id" query:"id" param:"id" header:"id"`
	Name string `json:"name" xml:"name" form:"name" query:"name" param:"name" header:"name"`
}

const (
	userJSON                    = `{"id":1,"name":"Jon Snow"}`
	usersJSON                   = `[{"id":1,"name":"Jon Snow"}]`
	userXML                     = `<user><id>1</id><name>Jon Snow</name></user>`
	userForm                    = `id=1&name=Jon Snow`
	invalidContent              = "invalid content"
	userJSONInvalidType         = `{"id":"1","name":"Jon Snow"}`
	userXMLConvertNumberError   = `<user><id>Number one</id><name>Jon Snow</name></user>`
	userXMLUnsupportedTypeError = `<user><>Number one</><name>Jon Snow</name></user>`
)

const userJSONPretty = `{
  "id": 1,
  "name": "Jon Snow"
}`

const userXMLPretty = `<user>
  <id>1</id>
  <name>Jon Snow</name>
</user>`

var dummyQuery = url.Values{"dummy": []string{"useless"}}

func TestEcho(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	// Router
	assert.NotNil(t, e.Router())

	e.HTTPErrorHandler(c, errors.New("error"))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)
}

func TestNewWithConfig(t *testing.T) {
	e := NewWithConfig(Config{})
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	e.GET("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "Hello, World!")
	})
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Equal(t, `Hello, World!`, rec.Body.String())
}

func TestNewDefaultFS(t *testing.T) {
	tempDir := t.TempDir()
	filename := filepath.Join(tempDir, "file.txt")
	if err := os.WriteFile(filename, []byte("hello"), 0644); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}

	var testCases = []struct {
		name          string
		givenDir      string
		whenName      string
		expectedError string
	}{
		{
			name:     "ok, can open absolute path",
			givenDir: tempDir,
			whenName: filename,
		},
		{
			name:     "ok, can open path to fs",
			givenDir: tempDir,
			whenName: "file.txt",
		},
		{
			name:          "nok, can not use ./ in path",
			givenDir:      tempDir,
			whenName:      "./file.txt",
			expectedError: `open ./file.txt: invalid argument`,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			myFs := NewDefaultFS(tc.givenDir)

			f, err := myFs.Open(tc.whenName)
			if tc.expectedError != "" {
				assert.EqualError(t, err, tc.expectedError)
				return
			}
			if err != nil {
				t.Fatalf("failed to read file: %v", err)
			}
			defer f.Close()

			contents, err := io.ReadAll(f)
			assert.NoError(t, err)
			assert.Equal(t, []byte("hello"), contents)
		})
	}
}

func TestNewDefaultFS_PrefixBoundaryAndRoot(t *testing.T) {
	parentDir := t.TempDir()
	rootDir := filepath.Join(parentDir, "app")
	if err := os.MkdirAll(filepath.Join(rootDir, "2"), 0755); err != nil {
		t.Fatalf("failed to create root dirs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "2", "file.txt"), []byte("inside-root-2"), 0644); err != nil {
		t.Fatalf("failed to write file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "index.html"), []byte("root-index"), 0644); err != nil {
		t.Fatalf("failed to write index.html: %v", err)
	}
	rootWithSep := rootDir + string(os.PathSeparator)
	siblingPath := filepath.Join(parentDir, "app2", "file.txt")

	t.Run("rejects sibling path sharing string prefix", func(t *testing.T) {
		for _, dir := range []string{rootDir, rootWithSep} {
			myFs := NewDefaultFS(dir)
			f, err := myFs.Open(siblingPath)
			if f != nil {
				_ = f.Close()
			}
			assert.ErrorIs(t, err, fs.ErrInvalid)
		}
	})

	t.Run("opens root directory by absolute path with or without trailing separator", func(t *testing.T) {
		for _, dir := range []string{rootDir, rootWithSep} {
			myFs := NewDefaultFS(dir)
			for _, target := range []string{rootDir, rootWithSep} {
				f, err := myFs.Open(target)
				if assert.NoError(t, err) {
					info, statErr := f.Stat()
					assert.NoError(t, statErr)
					assert.True(t, info.IsDir())
					_ = f.Close()
				}
			}
		}
	})

	t.Run("Context.File serves root index and rejects sibling prefix collision", func(t *testing.T) {
		e := New()
		e.Filesystem = NewDefaultFS(rootDir)
		e.GET("/root", func(c *Context) error {
			return c.File(rootDir)
		})
		e.GET("/sibling", func(c *Context) error {
			return c.File(siblingPath)
		})

		status, body := request(http.MethodGet, "/root", e)
		assert.Equal(t, http.StatusOK, status)
		assert.Equal(t, "root-index", body)

		status, _ = request(http.MethodGet, "/sibling", e)
		assert.Equal(t, http.StatusNotFound, status)
	})

	t.Run("opens filesystem root and child files", func(t *testing.T) {
		sep := string(os.PathSeparator)
		volRoot := filepath.VolumeName(rootDir) + sep
		for _, dir := range []string{volRoot, volRoot + sep + sep} {
			myFs := NewDefaultFS(dir)
			f, err := myFs.Open(volRoot)
			if assert.NoError(t, err) {
				info, statErr := f.Stat()
				assert.NoError(t, statErr)
				assert.True(t, info.IsDir())
				_ = f.Close()
			}

			f, err = myFs.Open(filepath.Join(rootDir, "index.html"))
			if assert.NoError(t, err) {
				contents, readErr := io.ReadAll(f)
				assert.NoError(t, readErr)
				assert.Equal(t, []byte("root-index"), contents)
				_ = f.Close()
			}
		}
	})

	t.Run("preserves dot segments in dir prefix", func(t *testing.T) {
		sep := string(os.PathSeparator)
		dotDir := parentDir + sep + "." + sep + "app"
		for _, dir := range []string{dotDir, dotDir + sep} {
			myFs := NewDefaultFS(dir)
			f, err := myFs.Open(dotDir + sep + "index.html")
			if assert.NoError(t, err) {
				contents, readErr := io.ReadAll(f)
				assert.NoError(t, readErr)
				assert.Equal(t, []byte("root-index"), contents)
				_ = f.Close()
			}

			f, err = myFs.Open(dotDir)
			if assert.NoError(t, err) {
				info, statErr := f.Stat()
				assert.NoError(t, statErr)
				assert.True(t, info.IsDir())
				_ = f.Close()
			}
		}
	})

	t.Run("preserves symlink traversal in dir prefix instead of lexically cleaning", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows resolves .. lexically before symlink traversal")
		}
		baseDir := t.TempDir()
		realApp := filepath.Join(baseDir, "app")
		otherNested := filepath.Join(baseDir, "other", "nested")
		otherApp := filepath.Join(baseDir, "other", "app")
		for _, dir := range []string{realApp, otherNested, otherApp} {
			if err := os.MkdirAll(dir, 0755); err != nil {
				t.Fatalf("failed to create dir %s: %v", dir, err)
			}
		}
		if err := os.WriteFile(filepath.Join(realApp, "file.txt"), []byte("base-app"), 0644); err != nil {
			t.Fatalf("failed to write base app file: %v", err)
		}
		if err := os.WriteFile(filepath.Join(otherApp, "file.txt"), []byte("other-app"), 0644); err != nil {
			t.Fatalf("failed to write other app file: %v", err)
		}

		linkPath := filepath.Join(baseDir, "link")
		if err := os.Symlink(otherNested, linkPath); err != nil {
			t.Fatalf("failed to create symlink: %v", err)
		}

		sep := string(os.PathSeparator)
		symlinkDir := linkPath + sep + ".." + sep + "app"
		for _, dir := range []string{symlinkDir, symlinkDir + sep} {
			myFs := NewDefaultFS(dir)

			// Opening the lexically cleaned path must be rejected instead of opening the symlink target.
			f, err := myFs.Open(filepath.Join(realApp, "file.txt"))
			if f != nil {
				_ = f.Close()
			}
			assert.ErrorIs(t, err, fs.ErrInvalid)

			// Opening via the original dir spelling must succeed and read from the symlink target.
			f, err = myFs.Open(symlinkDir + sep + "file.txt")
			if assert.NoError(t, err) {
				contents, readErr := io.ReadAll(f)
				assert.NoError(t, readErr)
				assert.Equal(t, []byte("other-app"), contents)
				_ = f.Close()
			}
		}
	})

	t.Run("handles empty dir and rejects unclean remainders", func(t *testing.T) {
		emptyFs := NewDefaultFS("")
		dFS, ok := emptyFs.(*defaultFS)
		require.True(t, ok)
		assert.Equal(t, "", dFS.prefix)

		target := filepath.Join(rootDir, "index.html")
		f, err := emptyFs.Open(target)
		if f != nil {
			_ = f.Close()
		}
		assert.Error(t, err)
		var pathErr *fs.PathError
		if assert.ErrorAs(t, err, &pathErr) {
			assert.Equal(t, target, pathErr.Path)
		}

		sep := string(os.PathSeparator)
		myFs := NewDefaultFS(rootDir)
		uncleanTargets := []string{
			rootDir + sep + sep + "index.html",
			filepath.Join(rootDir, "2") + sep,
			rootDir + sep + ".." + sep + "app" + sep + "index.html",
		}
		for _, unclean := range uncleanTargets {
			f, err := myFs.Open(unclean)
			if f != nil {
				_ = f.Close()
			}
			assert.ErrorIs(t, err, fs.ErrInvalid, "expected ErrInvalid for %q", unclean)
		}
	})
}

func TestEcho_StaticFS(t *testing.T) {
	dotsInFilenameFS := fstest.MapFS{
		// On Windows filename `%2f..` can not be created but in Linux it is possible.
		"%2f..": {Data: []byte("This filename is escaped to `/..` in URL.Path")},
	}

	var testCases = []struct {
		givenFs                              fs.FS
		name                                 string
		givenPrefix                          string
		givenFsRoot                          string
		givenEnablePathUnescapingStaticFiles bool
		whenURL                              string
		expectHeaderLocation                 string
		expectBodyStartsWith                 string
		expectStatus                         int
	}{
		{
			name:                 "ok",
			givenPrefix:          "/images",
			givenFs:              os.DirFS("./_fixture/images"),
			whenURL:              "/images/walle.png",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: string([]byte{0x89, 0x50, 0x4e, 0x47}),
		},
		{
			name:                 "ok, from sub fs",
			givenPrefix:          "/images",
			givenFs:              MustSubFS(os.DirFS("./_fixture/"), "images"),
			whenURL:              "/images/walle.png",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: string([]byte{0x89, 0x50, 0x4e, 0x47}),
		},
		{
			name:                 "No file",
			givenPrefix:          "/images",
			givenFs:              os.DirFS("_fixture/scripts"),
			whenURL:              "/images/bolt.png",
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                 "Directory",
			givenPrefix:          "/images",
			givenFs:              os.DirFS("_fixture/images"),
			whenURL:              "/images/",
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                 "Directory Redirect",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture/"),
			whenURL:              "/folder",
			expectStatus:         http.StatusMovedPermanently,
			expectHeaderLocation: "/folder/",
			expectBodyStartsWith: "",
		},
		{
			name:                 "Directory Redirect with non-root path",
			givenPrefix:          "/static",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/static",
			expectStatus:         http.StatusMovedPermanently,
			expectHeaderLocation: "/static/",
			expectBodyStartsWith: "",
		},
		{
			name:                 "Non-root prefix does not serve sibling path",
			givenPrefix:          "/static",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/staticimages/walle.png",
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                 "Prefixed directory 404 (request URL without slash)",
			givenPrefix:          "/folder/", // trailing slash will intentionally not match "/folder"
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/folder", // no trailing slash
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                 "Prefixed directory redirect (without slash redirect to slash)",
			givenPrefix:          "/folder", // no trailing slash shall match /folder and /folder/*
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/folder", // no trailing slash
			expectStatus:         http.StatusMovedPermanently,
			expectHeaderLocation: "/folder/",
			expectBodyStartsWith: "",
		},
		{
			name:                 "Directory with index.html",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: "<!doctype html>",
		},
		{
			name:                 "Prefixed directory with index.html (prefix ending with slash)",
			givenPrefix:          "/assets/",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/assets/",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: "<!doctype html>",
		},
		{
			name:                 "Prefixed directory with index.html (prefix ending without slash)",
			givenPrefix:          "/assets",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/assets/",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: "<!doctype html>",
		},
		{
			name:                 "Sub-directory with index.html",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture"),
			whenURL:              "/folder/",
			expectStatus:         http.StatusOK,
			expectBodyStartsWith: "<!doctype html>",
		},
		{
			name:                 "do not allow directory traversal (backslash - windows separator)",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture/"),
			whenURL:              `/..\\middleware/basic_auth.go`,
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "do not accept encoded dots in path (%2E%2E is `..`) to traverse within filesystem boundary",
			givenPrefix:                          "/",
			givenFs:                              os.DirFS("_fixture/"),
			givenEnablePathUnescapingStaticFiles: false,
			whenURL:                              `/dist/public/%2E%2E/private.txt`, // `/dist/public/../private.txt`
			expectStatus:                         http.StatusNotFound,
			expectBodyStartsWith:                 "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "nok, encoded dots (%2E%2E is `..`) are rejected after unescaping (GHSA-3pmx-cf9f-34xr)",
			givenPrefix:                          "/",
			givenFs:                              os.DirFS("_fixture/"),
			givenEnablePathUnescapingStaticFiles: true,
			whenURL:                              `/dist/public/%2E%2E/private.txt`, // `/dist/public/../private.txt`
			expectStatus:                         http.StatusNotFound,
			expectBodyStartsWith:                 "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "ok, file with space in name is served when path unescaping is enabled",
			givenPrefix:                          "/",
			givenFs:                              os.DirFS("_fixture/dist/public"),
			givenEnablePathUnescapingStaticFiles: true,
			whenURL:                              "/hello%20world.txt",
			expectStatus:                         http.StatusOK,
			expectBodyStartsWith:                 "hello world file",
		},
		{
			name:                 "do not allow directory traversal (slash - unix separator)",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture/"),
			whenURL:              `/../middleware/basic_auth.go`,
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                 "do not unescape path variables by default",
			givenPrefix:          "/",
			givenFs:              os.DirFS("_fixture/"),
			whenURL:              "/open.redirect.hackercom%2f..",
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "no open redirect when unescaping path variables in static handler",
			givenPrefix:                          "/",
			givenFs:                              os.DirFS("_fixture/"),
			givenEnablePathUnescapingStaticFiles: true,
			// `//open.redirect.hackercom/..` has empty and `..` segments after unescaping, so it is not served (and not
			// redirected to a location starting with `//`)
			whenURL:              "/%2fopen.redirect.hackercom%2f..",
			expectStatus:         http.StatusNotFound,
			expectBodyStartsWith: "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "reject an encoded filename alias whose decoded path has empty and dot segments",
			givenPrefix:                          "/",
			givenFs:                              dotsInFilenameFS,
			givenEnablePathUnescapingStaticFiles: false,
			whenURL:                              "/%2f..",
			expectStatus:                         http.StatusNotFound,
			expectHeaderLocation:                 "",
			expectBodyStartsWith:                 "{\"message\":\"Not Found\"}\n",
		},
		{
			name:                                 "serve a percent-containing filename when the percent sign is correctly escaped",
			givenPrefix:                          "/",
			givenFs:                              dotsInFilenameFS,
			givenEnablePathUnescapingStaticFiles: false,
			whenURL:                              "/%252f..",
			expectStatus:                         http.StatusOK,
			expectBodyStartsWith:                 "This filename is escaped to `/..` in URL.Path",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{
				EnablePathUnescapingStaticFiles: tc.givenEnablePathUnescapingStaticFiles,
			})

			tmpFs := tc.givenFs
			if tc.givenFsRoot != "" {
				tmpFs = MustSubFS(tmpFs, tc.givenFsRoot)
			}
			e.StaticFS(tc.givenPrefix, tmpFs)

			req := httptest.NewRequest(http.MethodGet, tc.whenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectStatus, rec.Code)
			body := rec.Body.String()
			if tc.expectBodyStartsWith != "" {
				assert.True(t, strings.HasPrefix(body, tc.expectBodyStartsWith))
			} else {
				assert.Equal(t, "", body)
			}

			if tc.expectHeaderLocation != "" {
				assert.Equal(t, tc.expectHeaderLocation, rec.Result().Header["Location"][0])
			} else {
				_, ok := rec.Result().Header["Location"]
				assert.False(t, ok)
			}
		})
	}
}

func TestStaticDirectoryHandlerAndRouterInconsistentEscaping(t *testing.T) {
	var testCases = []struct {
		name                                 string
		givenEnablePathUnescapingStaticFiles bool
		givenRouterUnescapePathParamValues   bool
		givenRouterUseEscapedPathForMatching bool
		whenURL                              string
		expectBody                           string
		expectStatus                         int
	}{
		{
			name:                                 "ok, file is served from not-forbidden path",
			givenEnablePathUnescapingStaticFiles: false,
			whenURL:                              "/test.txt",
			expectBody:                           "test.txt contents",
			expectStatus:                         http.StatusOK,
		},
		{
			name:                                 "ok, forbidden path is matched by route wildcard and forbidden by that",
			givenEnablePathUnescapingStaticFiles: false,
			whenURL:                              "/admin/private.txt",
			expectBody:                           "{\"message\":\"Forbidden\"}",
			expectStatus:                         http.StatusForbidden,
		},
		{
			name:                                 "ok, escaped filename from forbidden path is routed to guarded route",
			givenEnablePathUnescapingStaticFiles: false,
			givenRouterUnescapePathParamValues:   false,
			givenRouterUseEscapedPathForMatching: true, // Router uses escaped path (req.URL.RawPath) for matching
			whenURL:                              "/admin%2fprivate.txt",
			expectBody:                           "{\"message\":\"Forbidden\"}",
			expectStatus:                         http.StatusForbidden,
		},
		{
			name:                                 "ok, escaped filename from forbidden path is not unescaped and results 404",
			givenEnablePathUnescapingStaticFiles: false, // router path escaping and StaticDirectoryHandler is consistent
			whenURL:                              "/admin%2fprivate.txt",
			expectBody:                           "{\"message\":\"Not Found\"}",
			expectStatus:                         http.StatusNotFound,
		},
		{
			name:                                 "nok, escaped filename from forbidden path is unescaped and returns file contents (handler unescapes)",
			givenEnablePathUnescapingStaticFiles: true, // router path escaping and StaticDirectoryHandler is NOT consistent
			givenRouterUnescapePathParamValues:   false,
			whenURL:                              "/admin%2fprivate.txt",
			expectBody:                           "public/admin/private.txt - private file",
			expectStatus:                         http.StatusOK,
		},
		{
			name:                                 "nok, escaped filename from forbidden path is unescaped and returns file contents (router unescapes)",
			givenEnablePathUnescapingStaticFiles: false,
			givenRouterUnescapePathParamValues:   true, // router path escaping and StaticDirectoryHandler is NOT consistent
			whenURL:                              "/admin%2fprivate.txt",
			expectBody:                           "public/admin/private.txt - private file",
			expectStatus:                         http.StatusOK,
		},
		{
			name:                                 "nok, unescaped filename from forbidden path is escaped and returns file contents (router unescapes and method unescapes)",
			givenEnablePathUnescapingStaticFiles: true,
			givenRouterUnescapePathParamValues:   true, // consistent path unescaping - makes no difference
			whenURL:                              "/admin%2fprivate.txt",
			expectBody:                           "public/admin/private.txt - private file",
			expectStatus:                         http.StatusOK,
		},
		{
			name:                                 "ok, dot segments are rejected even when router uses escaped path (GHSA-3pmx-cf9f-34xr)",
			givenEnablePathUnescapingStaticFiles: false,
			givenRouterUnescapePathParamValues:   false,
			// With UseEscapedPathForMatching the router matches req.URL.Path. The file would resolve to
			// `admin/private.txt` after path.Clean(), so paths with dot segments are not served.
			givenRouterUseEscapedPathForMatching: true,
			whenURL:                              "/assets/../admin%2fprivate.txt",
			expectBody:                           `{"message":"Not Found"}`,
			expectStatus:                         http.StatusNotFound,
		},
		{
			name:         "ok, parent dot segment is rejected",
			whenURL:      "/assets/../admin/private.txt",
			expectBody:   `{"message":"Not Found"}`,
			expectStatus: http.StatusNotFound,
		},
		{
			name:         "ok, current dot segment is rejected",
			whenURL:      "/./admin/private.txt",
			expectBody:   `{"message":"Not Found"}`,
			expectStatus: http.StatusNotFound,
		},
		{
			name:         "ok, nested parent dot segments are rejected",
			whenURL:      "/a/b/../../admin/private.txt",
			expectBody:   `{"message":"Not Found"}`,
			expectStatus: http.StatusNotFound,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRouter(RouterConfig{
				UnescapePathParamValues:   tc.givenRouterUnescapePathParamValues,
				UseEscapedPathForMatching: tc.givenRouterUseEscapedPathForMatching,
			})
			e := NewWithConfig(Config{
				EnablePathUnescapingStaticFiles: tc.givenEnablePathUnescapingStaticFiles,
				Router:                          r,
				Filesystem:                      os.DirFS("./_fixture/dist"),
			})

			// 0.
			// given folder structure:
			// private.txt
			// public/
			// public/index.html
			// public/text.txt
			// public/admin/private.txt

			// 1. share `public/` folder contents from the server root. This folder actually contains subfolder `admin` which
			// contents we want to forbid from downloading
			e.Static("/", "public")

			// 2. naively assume that everything under /admin folder is now forbidden
			e.GET("/admin/*", func(c *Context) error {
				return ErrForbidden
			})

			req := httptest.NewRequest(http.MethodGet, tc.whenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectStatus, rec.Code)
			body := strings.TrimRight(rec.Body.String(), "\r\n")
			assert.Equal(t, tc.expectBody, body)
		})
	}
}

func TestEcho_FileFS(t *testing.T) {
	var testCases = []struct {
		whenFS           fs.FS
		name             string
		whenPath         string
		whenFile         string
		givenURL         string
		expectStartsWith []byte
		expectCode       int
	}{
		{
			name:             "ok",
			whenPath:         "/walle",
			whenFS:           os.DirFS("_fixture/images"),
			whenFile:         "walle.png",
			givenURL:         "/walle",
			expectCode:       http.StatusOK,
			expectStartsWith: []byte{0x89, 0x50, 0x4e},
		},
		{
			name:             "nok, requesting invalid path",
			whenPath:         "/walle",
			whenFS:           os.DirFS("_fixture/images"),
			whenFile:         "walle.png",
			givenURL:         "/walle.png",
			expectCode:       http.StatusNotFound,
			expectStartsWith: []byte(`{"message":"Not Found"}`),
		},
		{
			name:             "nok, serving not existent file from filesystem",
			whenPath:         "/walle",
			whenFS:           os.DirFS("_fixture/images"),
			whenFile:         "not-existent.png",
			givenURL:         "/walle",
			expectCode:       http.StatusNotFound,
			expectStartsWith: []byte(`{"message":"Not Found"}`),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			e.FileFS(tc.whenPath, tc.whenFile, tc.whenFS)

			req := httptest.NewRequest(http.MethodGet, tc.givenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectCode, rec.Code)

			body := rec.Body.Bytes()
			if len(body) > len(tc.expectStartsWith) {
				body = body[:len(tc.expectStartsWith)]
			}
			assert.Equal(t, tc.expectStartsWith, body)
		})
	}
}

func TestEcho_StaticPanic(t *testing.T) {
	var testCases = []struct {
		name      string
		givenRoot string
	}{
		{
			name:      "panics for ../",
			givenRoot: "../assets",
		},
		{
			name:      "panics for /",
			givenRoot: "/assets",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()
			e.Filesystem = os.DirFS("./")

			assert.Panics(t, func() {
				e.Static("../assets", tc.givenRoot)
			})
		})
	}
}

func TestEchoStaticRedirectIndex(t *testing.T) {
	e := New()

	// HandlerFunc
	ri := e.Static("/static", "_fixture")
	assert.Equal(t, http.MethodGet, ri.Method)
	assert.Equal(t, "/static/*", ri.Path)
	assert.Equal(t, "GET:/static/*", ri.Name)
	assert.Equal(t, []string{"*"}, ri.Parameters)

	ctx, cancel := stdContext.WithTimeout(stdContext.Background(), 200*time.Millisecond)
	defer cancel()
	addr, err := startOnRandomPort(ctx, e)
	if err != nil {
		assert.Fail(t, err.Error())
	}

	code, body, err := doGet(fmt.Sprintf("http://%v/static", addr))
	assert.NoError(t, err)
	assert.True(t, strings.HasPrefix(body, "<!doctype html>"))
	assert.Equal(t, http.StatusOK, code)
}

func TestEchoFile(t *testing.T) {
	var testCases = []struct {
		name             string
		givenPath        string
		givenFile        string
		whenPath         string
		expectStartsWith string
		expectCode       int
	}{
		{
			name:             "ok",
			givenPath:        "/walle",
			givenFile:        "_fixture/images/walle.png",
			whenPath:         "/walle",
			expectCode:       http.StatusOK,
			expectStartsWith: string([]byte{0x89, 0x50, 0x4e}),
		},
		{
			name:             "ok with relative path",
			givenPath:        "/",
			givenFile:        "./go.mod",
			whenPath:         "/",
			expectCode:       http.StatusOK,
			expectStartsWith: "module github.com/labstack/echo/v",
		},
		{
			name:             "nok file does not exist",
			givenPath:        "/",
			givenFile:        "./this-file-does-not-exist",
			whenPath:         "/",
			expectCode:       http.StatusNotFound,
			expectStartsWith: "{\"message\":\"Not Found\"}\n",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New() // we are using echo.defaultFS instance
			e.File(tc.givenPath, tc.givenFile)

			c, b := request(http.MethodGet, tc.whenPath, e)
			assert.Equal(t, tc.expectCode, c)

			if len(b) > len(tc.expectStartsWith) {
				b = b[:len(tc.expectStartsWith)]
			}
			assert.Equal(t, tc.expectStartsWith, b)
		})
	}
}

func TestEchoMiddleware(t *testing.T) {
	e := New()
	buf := new(bytes.Buffer)

	e.Pre(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			// before route match is found RouteInfo does not exist
			assert.Equal(t, RouteInfo{}, c.RouteInfo())
			buf.WriteString("-1")
			return next(c)
		}
	})

	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("1")
			return next(c)
		}
	})

	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("2")
			return next(c)
		}
	})

	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("3")
			return next(c)
		}
	})

	// Route
	e.GET("/", func(c *Context) error {
		return c.String(http.StatusOK, "OK")
	})

	c, b := request(http.MethodGet, "/", e)
	assert.Equal(t, "-1123", buf.String())
	assert.Equal(t, http.StatusOK, c)
	assert.Equal(t, "OK", b)
}

func TestEchoMiddlewareError(t *testing.T) {
	e := New()
	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			return errors.New("error")
		}
	})
	e.GET("/", notFoundHandler)
	c, _ := request(http.MethodGet, "/", e)
	assert.Equal(t, http.StatusInternalServerError, c)
}

func TestEchoHandler(t *testing.T) {
	e := New()

	// HandlerFunc
	e.GET("/ok", func(c *Context) error {
		return c.String(http.StatusOK, "OK")
	})

	c, b := request(http.MethodGet, "/ok", e)
	assert.Equal(t, http.StatusOK, c)
	assert.Equal(t, "OK", b)
}

func TestEchoWrapHandler(t *testing.T) {
	e := New()

	var actualID string
	var actualPattern string
	e.GET("/:id", WrapHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("test"))
		actualID = r.PathValue("id")
		actualPattern = r.Pattern
	})))

	req := httptest.NewRequest(http.MethodGet, "/123", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "test", rec.Body.String())
	assert.Equal(t, "123", actualID)
	assert.Equal(t, "/:id", actualPattern)
}

func TestEchoWrapMiddleware(t *testing.T) {
	e := New()

	var actualID string
	var actualPattern string
	e.Use(WrapMiddleware(func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			actualID = r.PathValue("id")
			actualPattern = r.Pattern
			h.ServeHTTP(w, r)
		})
	}))

	e.GET("/:id", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	req := httptest.NewRequest(http.MethodGet, "/123", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Equal(t, "OK", rec.Body.String())
	assert.Equal(t, "123", actualID)
	assert.Equal(t, "/:id", actualPattern)
}

func TestEchoConnect(t *testing.T) {
	e := New()

	ri := e.CONNECT("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodConnect, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodConnect+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodConnect, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoDelete(t *testing.T) {
	e := New()

	ri := e.DELETE("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodDelete, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodDelete+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodDelete, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoGet(t *testing.T) {
	e := New()

	ri := e.GET("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodGet, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodGet+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodGet, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoHead(t *testing.T) {
	e := New()

	ri := e.HEAD("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodHead, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodHead+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodHead, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoOptions(t *testing.T) {
	e := New()

	ri := e.OPTIONS("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodOptions, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodOptions+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodOptions, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoPatch(t *testing.T) {
	e := New()

	ri := e.PATCH("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodPatch, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodPatch+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodPatch, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoPost(t *testing.T) {
	e := New()

	ri := e.POST("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodPost, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodPost+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodPost, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoPut(t *testing.T) {
	e := New()

	ri := e.PUT("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodPut, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodPut+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodPut, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoTrace(t *testing.T) {
	e := New()

	ri := e.TRACE("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, http.MethodTrace, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, http.MethodTrace+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodTrace, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEchoQuery(t *testing.T) {
	e := New()

	ri := e.QUERY("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})

	assert.Equal(t, QUERY, ri.Method)
	assert.Equal(t, "/", ri.Path)
	assert.Equal(t, QUERY+":/", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(QUERY, "/", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, "OK", body)
}

func TestEcho_Any(t *testing.T) {
	e := New()

	ri := e.Any("/activate", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK from ANY")
	})

	assert.Equal(t, RouteAny, ri.Method)
	assert.Equal(t, "/activate", ri.Path)
	assert.Equal(t, RouteAny+":/activate", ri.Name)
	assert.Nil(t, ri.Parameters)

	status, body := request(http.MethodTrace, "/activate", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, `OK from ANY`, body)
}

func TestEcho_Any_matchesArbitraryMethod(t *testing.T) {
	e := New()

	e.Any("/activate", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK from ANY")
	})

	// ARBITRARY-METHOD is not one of Echo's known HTTP methods; the RouteAny
	// fallback must still match it.
	status, body := request("ARBITRARY-METHOD", "/activate", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, `OK from ANY`, body)
}

func TestEcho_Any_hasLowerPriority(t *testing.T) {
	e := New()

	e.Any("/activate", func(c *Context) error {
		return c.String(http.StatusTeapot, "ANY")
	})
	e.GET("/activate", func(c *Context) error {
		return c.String(http.StatusLocked, "GET")
	})

	status, body := request(http.MethodTrace, "/activate", e)
	assert.Equal(t, http.StatusTeapot, status)
	assert.Equal(t, `ANY`, body)

	status, body = request(http.MethodGet, "/activate", e)
	assert.Equal(t, http.StatusLocked, status)
	assert.Equal(t, `GET`, body)
}

func TestEchoMatch(t *testing.T) { // JFC
	e := New()
	ris := e.Match([]string{http.MethodGet, http.MethodPost}, "/", func(c *Context) error {
		return c.String(http.StatusOK, "Match")
	})
	assert.Len(t, ris, 2)
}

func TestEchoServeHTTPPathEncoding(t *testing.T) {
	e := New()
	e.GET("/with/slash", func(c *Context) error {
		return c.String(http.StatusOK, "/with/slash")
	})
	e.GET("/:id", func(c *Context) error {
		return c.String(http.StatusOK, c.Param("id"))
	})

	var testCases = []struct {
		name         string
		whenURL      string
		expectURL    string
		expectStatus int
	}{
		{
			name:         "url with encoding is not decoded for routing",
			whenURL:      "/with%2Fslash",
			expectURL:    "with%2Fslash", // `%2F` is not decoded to `/` for routing
			expectStatus: http.StatusOK,
		},
		{
			name:         "url without encoding is used as is",
			whenURL:      "/with/slash",
			expectURL:    "/with/slash",
			expectStatus: http.StatusOK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.whenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectStatus, rec.Code)
			assert.Equal(t, tc.expectURL, rec.Body.String())
		})
	}
}

func TestEchoGroup(t *testing.T) {
	e := New()
	buf := new(bytes.Buffer)
	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("0")
			return next(c)
		}
	})
	h := func(c *Context) error {
		return c.NoContent(http.StatusOK)
	}

	//--------
	// Routes
	//--------

	e.GET("/users", h)

	// Group
	g1 := e.Group("/group1")
	g1.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("1")
			return next(c)
		}
	})
	g1.GET("", h)

	// Nested groups with middleware
	g2 := e.Group("/group2")
	g2.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("2")
			return next(c)
		}
	})
	g3 := g2.Group("/group3")
	g3.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			buf.WriteString("3")
			return next(c)
		}
	})
	g3.GET("", h)

	request(http.MethodGet, "/users", e)
	assert.Equal(t, "0", buf.String())

	buf.Reset()
	request(http.MethodGet, "/group1", e)
	assert.Equal(t, "01", buf.String())

	buf.Reset()
	request(http.MethodGet, "/group2/group3", e)
	assert.Equal(t, "023", buf.String())
}

func TestEcho_RouteNotFound(t *testing.T) {
	var testCases = []struct {
		expectRoute any
		name        string
		whenURL     string
		expectCode  int
	}{
		{
			name:        "404, route to static not found handler /a/c/xx",
			whenURL:     "/a/c/xx",
			expectRoute: "GET /a/c/xx",
			expectCode:  http.StatusNotFound,
		},
		{
			name:        "404, route to path param not found handler /a/:file",
			whenURL:     "/a/echo.exe",
			expectRoute: "GET /a/:file",
			expectCode:  http.StatusNotFound,
		},
		{
			name:        "404, route to any not found handler /*",
			whenURL:     "/b/echo.exe",
			expectRoute: "GET /*",
			expectCode:  http.StatusNotFound,
		},
		{
			name:        "200, route /a/c/df to /a/c/df",
			whenURL:     "/a/c/df",
			expectRoute: "GET /a/c/df",
			expectCode:  http.StatusOK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := New()

			okHandler := func(c *Context) error {
				return c.String(http.StatusOK, c.Request().Method+" "+c.Path())
			}
			notFoundHandler := func(c *Context) error {
				return c.String(http.StatusNotFound, c.Request().Method+" "+c.Path())
			}

			e.GET("/", okHandler)
			e.GET("/a/c/df", okHandler)
			e.GET("/a/b*", okHandler)
			e.PUT("/*", okHandler)

			e.RouteNotFound("/a/c/xx", notFoundHandler)  // static
			e.RouteNotFound("/a/:file", notFoundHandler) // param
			e.RouteNotFound("/*", notFoundHandler)       // any

			req := httptest.NewRequest(http.MethodGet, tc.whenURL, nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectCode, rec.Code)
			assert.Equal(t, tc.expectRoute, rec.Body.String())
		})
	}
}

func TestEchoNotFound(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/files", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	assert.Equal(t, http.StatusNotFound, rec.Code)
}

func TestEchoMethodNotAllowed(t *testing.T) {
	e := New()

	e.GET("/", func(c *Context) error {
		return c.String(http.StatusOK, "Echo!")
	})
	req := httptest.NewRequest(http.MethodPost, "/", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
	assert.Equal(t, "OPTIONS, GET", rec.Header().Get(HeaderAllow))
}

func TestEcho_OnAddRoute(t *testing.T) {
	exampleRoute := Route{
		Method:      http.MethodGet,
		Path:        "/api/files/:id",
		Handler:     notFoundHandler,
		Middlewares: nil,
		Name:        "x",
	}

	var testCases = []struct {
		whenRoute   Route
		whenError   error
		name        string
		expectError string
		expectAdded []string
		expectLen   int
	}{
		{
			name:        "ok",
			whenRoute:   exampleRoute,
			whenError:   nil,
			expectAdded: []string{"/static", "/api/files/:id"},
			expectError: "",
			expectLen:   2,
		},
		{
			name:        "nok, error is returned",
			whenRoute:   exampleRoute,
			whenError:   errors.New("nope"),
			expectAdded: []string{"/static"},
			expectError: "nope",
			expectLen:   1,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {

			e := New()

			added := make([]string, 0)
			cnt := 0
			e.OnAddRoute = func(route Route) error {
				if cnt > 0 && tc.whenError != nil { // we want to GET /static to succeed for nok tests
					return tc.whenError
				}
				cnt++
				added = append(added, route.Path)
				return nil
			}

			e.GET("/static", notFoundHandler)

			var err error
			_, err = e.AddRoute(tc.whenRoute)

			if tc.expectError != "" {
				assert.EqualError(t, err, tc.expectError)
			} else {
				assert.NoError(t, err)
			}

			assert.Len(t, e.Router().Routes(), tc.expectLen)
			assert.Equal(t, tc.expectAdded, added)
		})
	}
}

func TestEchoContext(t *testing.T) {
	e := New()
	c := e.AcquireContext()
	assert.IsType(t, new(Context), c)
	e.ReleaseContext(c)
}

func TestEchoServeHTTPClearsPathValuesBeforePooling(t *testing.T) {
	e := New()
	var pooled *Context
	e.GET("/a/:id/:token", func(c *Context) error {
		pooled = c
		return c.NoContent(http.StatusOK)
	})

	e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/a/1/secret", nil))

	// pooled now sits in the pool; it must not keep the request's path values alive.
	assert.Empty(t, *pooled.pathValues)
	for i, pv := range (*pooled.pathValues)[:cap(*pooled.pathValues)] {
		assert.Equal(t, PathValue{}, pv, "pathValues backing array element %d should be zeroed", i)
	}
}

func TestPreMiddlewares(t *testing.T) {
	e := New()
	assert.Equal(t, 0, len(e.PreMiddlewares()))

	e.Pre(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			return next(c)
		}
	})

	assert.Equal(t, 1, len(e.PreMiddlewares()))
}

func TestMiddlewares(t *testing.T) {
	e := New()
	assert.Equal(t, 0, len(e.Middlewares()))

	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			return next(c)
		}
	})

	assert.Equal(t, 1, len(e.Middlewares()))
}

func TestEcho_Start(t *testing.T) {
	e := New()
	e.GET("/", func(c *Context) error {
		return c.String(http.StatusTeapot, "OK")
	})
	rndPort, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer rndPort.Close()
	errChan := make(chan error, 1)
	go func() {
		errChan <- e.Start(rndPort.Addr().String())
	}()

	select {
	case <-time.After(250 * time.Millisecond):
		t.Fatal("start did not error out")
	case err := <-errChan:
		expectContains := "bind: address already in use"
		if runtime.GOOS == "windows" {
			expectContains = "bind: Only one usage of each socket address"
		}
		assert.Contains(t, err.Error(), expectContains)
	}
}

func request(method, path string, e *Echo) (int, string) {
	req := httptest.NewRequest(method, path, nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

type customError struct {
	Code    int
	Message string
}

func (ce *customError) StatusCode() int {
	return ce.Code
}

func (ce *customError) MarshalJSON() ([]byte, error) {
	return fmt.Appendf(nil, `{"x":"%v"}`, ce.Message), nil
}

func (ce *customError) Error() string {
	return ce.Message
}

func TestDefaultHTTPErrorHandler(t *testing.T) {
	var testCases = []struct {
		whenError        error
		name             string
		whenMethod       string
		expectBody       string
		expectLogged     string
		expectStatus     int
		givenExposeError bool
		givenLoggerFunc  bool
	}{
		{
			name:             "ok, expose error = true, HTTPError, no wrapped err",
			givenExposeError: true,
			whenError:        &HTTPError{Code: http.StatusTeapot, Message: "my_error"},
			expectStatus:     http.StatusTeapot,
			expectBody:       `{"message":"my_error"}` + "\n",
		},
		{
			name:             "ok, expose error = true, HTTPError + wrapped error",
			givenExposeError: true,
			whenError:        HTTPError{Code: http.StatusTeapot, Message: "my_error"}.Wrap(errors.New("internal_error")),
			expectStatus:     http.StatusTeapot,
			expectBody:       `{"error":"internal_error","message":"my_error"}` + "\n",
		},
		{
			name:             "ok, expose error = true, HTTPError + wrapped HTTPError",
			givenExposeError: true,
			whenError:        HTTPError{Code: http.StatusTeapot, Message: "my_error"}.Wrap(&HTTPError{Code: http.StatusTeapot, Message: "early_error"}),
			expectStatus:     http.StatusTeapot,
			expectBody:       `{"error":"code=418, message=early_error","message":"my_error"}` + "\n",
		},
		{
			name:         "ok, expose error = false, HTTPError",
			whenError:    &HTTPError{Code: http.StatusTeapot, Message: "my_error"},
			expectStatus: http.StatusTeapot,
			expectBody:   `{"message":"my_error"}` + "\n",
		},
		{
			name:         "ok, expose error = false, HTTPError, no message",
			whenError:    &HTTPError{Code: http.StatusTeapot, Message: ""},
			expectStatus: http.StatusTeapot,
			expectBody:   `{"message":"I'm a teapot"}` + "\n",
		},
		{
			name:         "ok, expose error = false, HTTPError + internal HTTPError",
			whenError:    HTTPError{Code: http.StatusTooEarly, Message: "my_error"}.Wrap(&HTTPError{Code: http.StatusTeapot, Message: "early_error"}),
			expectStatus: http.StatusTooEarly,
			expectBody:   `{"message":"my_error"}` + "\n",
		},
		{
			name:             "ok, expose error = true, Error",
			givenExposeError: true,
			whenError:        fmt.Errorf("my errors wraps: %w", errors.New("internal_error")),
			expectStatus:     http.StatusInternalServerError,
			expectBody:       `{"error":"my errors wraps: internal_error","message":"Internal Server Error"}` + "\n",
		},
		{
			name:         "ok, expose error = false, Error",
			whenError:    fmt.Errorf("my errors wraps: %w", errors.New("internal_error")),
			expectStatus: http.StatusInternalServerError,
			expectBody:   `{"message":"Internal Server Error"}` + "\n",
		},
		{
			name:             "ok, http.HEAD, expose error = true, Error",
			givenExposeError: true,
			whenMethod:       http.MethodHead,
			whenError:        fmt.Errorf("my errors wraps: %w", errors.New("internal_error")),
			expectStatus:     http.StatusInternalServerError,
			expectBody:       ``,
		},
		{
			name:         "ok, custom error implement MarshalJSON + HTTPStatusCoder",
			whenMethod:   http.MethodGet,
			whenError:    &customError{Code: http.StatusTeapot, Message: "custom error msg"},
			expectStatus: http.StatusTeapot,
			expectBody:   `{"x":"custom error msg"}` + "\n",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			buf := new(bytes.Buffer)
			e := New()
			e.Logger = slog.New(slog.DiscardHandler)
			e.Any("/path", func(c *Context) error {
				return tc.whenError
			})

			e.HTTPErrorHandler = DefaultHTTPErrorHandler(tc.givenExposeError)

			method := http.MethodGet
			if tc.whenMethod != "" {
				method = tc.whenMethod
			}
			c, b := request(method, "/path", e)

			assert.Equal(t, tc.expectStatus, c)
			assert.Equal(t, tc.expectBody, b)
			assert.Equal(t, tc.expectLogged, buf.String())
		})
	}
}

func TestHTTPErrorHandlers_ClearRepresentationHeaders(t *testing.T) {
	handlers := map[string]struct {
		handler     HTTPErrorHandler
		contentType string
	}{
		"default":         {DefaultHTTPErrorHandler(false), MIMEApplicationJSON},
		"problem details": {ProblemDetailsHTTPErrorHandler(false), MIMEApplicationProblemJSON},
	}
	for name, tt := range handlers {
		t.Run(name, func(t *testing.T) {
			e := New()
			e.HTTPErrorHandler = tt.handler
			e.GET("/", func(c *Context) error {
				h := c.Response().Header()
				h.Set(HeaderContentEncoding, "br")
				h.Set(HeaderContentLength, "5000")
				h.Set(HeaderContentDisposition, `attachment; filename="report.csv"`)
				h.Set("ETag", `"v1"`)
				return ErrNotFound
			})
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNotFound, rec.Code)
			for _, name := range []string{HeaderContentEncoding, HeaderContentLength, HeaderContentDisposition} {
				assert.Empty(t, rec.Header().Get(name), name)
			}
			assert.Equal(t, tt.contentType, rec.Header().Get(HeaderContentType))
			assert.Equal(t, `"v1"`, rec.Header().Get("ETag"))
		})
	}
}

type encodingResponseWriter struct {
	http.ResponseWriter
}

func (w *encodingResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func TestDefaultHTTPErrorHandler_ClearsEncodingOfWrappedResponse(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetResponse(&encodingResponseWriter{ResponseWriter: c.Response()})
	c.Response().Header().Set(HeaderContentEncoding, "gzip")
	c.Response().Header().Set(HeaderContentLength, "5000")

	DefaultHTTPErrorHandler(false)(c, ErrNotFound)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Empty(t, rec.Header().Get(HeaderContentEncoding))
	assert.Empty(t, rec.Header().Get(HeaderContentLength))
}

func TestDefaultHTTPErrorHandler_CommitedResponse(t *testing.T) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	resp := httptest.NewRecorder()
	c := e.NewContext(req, resp)

	c.orgResponse.Committed = true
	errHandler := DefaultHTTPErrorHandler(false)

	errHandler(c, errors.New("my_error"))
	assert.Equal(t, http.StatusOK, resp.Code)
}

func TestRouterAutoHandleHEADFullHTTPHandlerFlow(t *testing.T) {
	tests := []struct {
		name                string
		givenAutoHandleHEAD bool
		whenMethod          string
		expectBody          string
		expectCode          int
		expectContentLength string
	}{
		{
			name:                "AutoHandleHEAD disabled - HEAD returns 405",
			givenAutoHandleHEAD: false,
			whenMethod:          http.MethodHead,
			expectCode:          http.StatusMethodNotAllowed,
			expectBody:          "",
		},
		{
			name:                "AutoHandleHEAD enabled - HEAD returns 200 with Content-Length",
			givenAutoHandleHEAD: true,
			whenMethod:          http.MethodHead,
			expectCode:          http.StatusOK,
			expectBody:          "",
			expectContentLength: "4",
		},
		{
			name:                "GET request works normally with AutoHandleHEAD enabled",
			givenAutoHandleHEAD: true,
			whenMethod:          http.MethodGet,
			expectCode:          http.StatusOK,
			expectBody:          "test",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{
				Router: NewRouter(RouterConfig{
					AutoHandleHEAD: tc.givenAutoHandleHEAD,
				}),
			})

			e.GET("/hello", func(c *Context) error {
				return c.String(http.StatusOK, "test")
			})

			req := httptest.NewRequest(tc.whenMethod, "/hello", nil)
			rec := httptest.NewRecorder()

			e.ServeHTTP(rec, req)

			assert.Equal(t, tc.expectCode, rec.Code)
			assert.Equal(t, tc.expectContentLength, rec.Header().Get(HeaderContentLength))
			assert.Equal(t, tc.expectBody, rec.Body.String())
		})
	}
}

func TestAutoHeadExplicitHeadTakesPrecedence(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{
			AutoHandleHEAD: true,
		}),
	})

	// Register explicit HEAD route FIRST with custom behavior
	e.HEAD("/api/users", func(c *Context) error {
		c.Response().Header().Set("X-Custom-Header", "explicit-head")
		return c.NoContent(http.StatusTeapot)
	})

	e.GET("/api/users", func(c *Context) error {
		return c.JSON(http.StatusNotFound, map[string]string{"name": "John"})
	})

	req := httptest.NewRequest(http.MethodHead, "/api/users", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusTeapot, rec.Code)
	assert.Equal(t, "explicit-head", rec.Header().Get("X-Custom-Header"))
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_AllowHeader(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})
	e.GET("/users", func(c *Context) error {
		return c.String(http.StatusOK, "users")
	})

	for _, method := range []string{http.MethodPut, http.MethodOptions} {
		req := httptest.NewRequest(method, "/users", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		assert.Equal(t, "OPTIONS, GET, HEAD", rec.Header().Get(HeaderAllow), method)
	}
}

func TestRouterAutoHandleHEAD_PathParams(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/users/:id", func(c *Context) error {
		return c.String(http.StatusOK, "id="+c.Param("id"))
	})

	req := httptest.NewRequest(http.MethodHead, "/users/42", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, fmt.Sprintf("%d", len("id=42")), rec.Header().Get(HeaderContentLength))
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_MultipleWriteCalls(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/multi", func(c *Context) error {
		c.Response().WriteHeader(http.StatusOK)
		c.Response().Write([]byte("foo")) // 3
		c.Response().Write([]byte("bar")) // 3
		return nil
	})

	req := httptest.NewRequest(http.MethodHead, "/multi", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "6", rec.Header().Get(HeaderContentLength))
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_ExplicitContentLength(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/explicit", func(c *Context) error {
		c.Response().Header().Set(HeaderContentLength, "1000")
		return c.String(http.StatusOK, "short")
	})

	req := httptest.NewRequest(http.MethodHead, "/explicit", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, "1000", rec.Header().Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_TransferEncoding(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/chunked", func(c *Context) error {
		c.Response().Header().Set("Transfer-Encoding", "chunked")
		return c.String(http.StatusOK, "data")
	})

	req := httptest.NewRequest(http.MethodHead, "/chunked", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, "", rec.Header().Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_204Response(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/nocontent", func(c *Context) error {
		return c.NoContent(http.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodHead, "/nocontent", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Equal(t, "", rec.Header().Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_304Response(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/notmodified", func(c *Context) error {
		return c.NoContent(http.StatusNotModified)
	})

	req := httptest.NewRequest(http.MethodHead, "/notmodified", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotModified, rec.Code)
	assert.Equal(t, "", rec.Header().Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_CustomResponseHeaders(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/headers", func(c *Context) error {
		c.Response().Header().Set("X-Foo", "bar")
		return c.String(http.StatusOK, "body")
	})

	req := httptest.NewRequest(http.MethodHead, "/headers", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, "bar", rec.Header().Get("X-Foo"))
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_ContentType(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/json", func(c *Context) error {
		return c.JSON(http.StatusOK, map[string]string{"key": "value"})
	})

	req := httptest.NewRequest(http.MethodHead, "/json", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Header().Get(HeaderContentType), MIMEApplicationJSON)
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_WithMiddleware(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})
	e.Use(func(next HandlerFunc) HandlerFunc {
		return func(c *Context) error {
			c.Response().Header().Set("X-Middleware", "ran")
			return next(c)
		}
	})

	e.GET("/mw", func(c *Context) error {
		return c.String(http.StatusOK, "body")
	})

	req := httptest.NewRequest(http.MethodHead, "/mw", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, "ran", rec.Header().Get("X-Middleware"))
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_HandlerError_ErrorHandlerRuns(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/err", func(c *Context) error {
		return ErrBadRequest
	})

	req := httptest.NewRequest(http.MethodHead, "/err", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "", rec.Body.String())
}

func TestRouterAutoHandleHEAD_NoGetRoute_Returns405(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.POST("/post-only", func(c *Context) error {
		return c.String(http.StatusOK, "ok")
	})

	req := httptest.NewRequest(http.MethodHead, "/post-only", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusMethodNotAllowed, rec.Code)
}

func TestRouterAutoHandleHEAD_AnyRoute_NotWrapped(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.Any("/resource", func(c *Context) error {
		return c.String(http.StatusOK, "any-body")
	})

	req := httptest.NewRequest(http.MethodHead, "/resource", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "any-body", rec.Body.String())
	// Content-Length must NOT be injected by wrapHeadHandler for RouteAny
	assert.Equal(t, "", rec.Header().Get(HeaderContentLength))
}

func TestRouterAutoHandleHEAD_CatchAllRoute(t *testing.T) {
	e := NewWithConfig(Config{
		Router: NewRouter(RouterConfig{AutoHandleHEAD: true}),
	})

	e.GET("/*", func(c *Context) error {
		return c.String(http.StatusOK, "wildcard")
	})

	req := httptest.NewRequest(http.MethodHead, "/anything/here", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, fmt.Sprintf("%d", len("wildcard")), rec.Header().Get(HeaderContentLength))
	assert.Equal(t, "", rec.Body.String())
}

func benchmarkEchoRoutes(b *testing.B, routes []testRoute) {
	e := New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	u := req.URL
	w := httptest.NewRecorder()

	b.ReportAllocs()

	// Add routes
	for _, route := range routes {
		e.Add(route.Method, route.Path, func(c *Context) error {
			return nil
		})
	}

	// Find routes
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		for _, route := range routes {
			req.Method = route.Method
			u.Path = route.Path
			e.ServeHTTP(w, req)
		}
	}
}

func BenchmarkEchoStaticRoutes(b *testing.B) {
	benchmarkEchoRoutes(b, staticRoutes)
}

func BenchmarkEchoStaticRoutesMisses(b *testing.B) {
	benchmarkEchoRoutes(b, staticRoutes)
}

func BenchmarkEchoGitHubAPI(b *testing.B) {
	benchmarkEchoRoutes(b, gitHubAPI)
}

func BenchmarkEchoGitHubAPIMisses(b *testing.B) {
	benchmarkEchoRoutes(b, gitHubAPI)
}

func BenchmarkEchoParseAPI(b *testing.B) {
	benchmarkEchoRoutes(b, parseAPI)
}

func TestSanitizeURI(t *testing.T) {
	var testCases = []struct {
		whenURI string
		expect  string
	}{
		{whenURI: "/path/", expect: "/path/"},
		{whenURI: "//example.com/", expect: "/example.com/"},
		{whenURI: "/\t/example.com/", expect: "/%09/example.com/"},
		{whenURI: "/\t\\example.com/", expect: "/%09\\example.com/"},
		{whenURI: "/\x7f/example.com/", expect: "/%7F/example.com/"},
	}
	for _, tc := range testCases {
		t.Run(tc.whenURI, func(t *testing.T) {
			assert.Equal(t, tc.expect, sanitizeURI(tc.whenURI))
		})
	}
}

func TestEcho_StaticDirectoryRedirect_controlCharacters(t *testing.T) {
	// GHSA-v753-g4cw-jm48: a tab before `/` must not turn the directory redirect into `//host`.
	e := New()
	e.StaticFS("/", fstest.MapFS{"\t/evil.example/x.txt": {Data: []byte("x")}})

	req := httptest.NewRequest(http.MethodGet, "/%09/evil.example", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	location := rec.Header().Get(HeaderLocation)
	assert.Equal(t, http.StatusMovedPermanently, rec.Code)
	assert.False(t, strings.ContainsAny(location, "\t\r\n"), "Location must not contain raw control characters: %q", location)
	assert.Equal(t, "/%09/evil.example/", location)
}

func TestStaticDirectoryHandler_emptySegmentIsRejected(t *testing.T) {
	// GHSA-3pmx-cf9f-34xr: `//admin/private.txt` must not bypass the guarded `/admin/*` route.
	e := NewWithConfig(Config{Filesystem: os.DirFS("./_fixture/dist")})
	e.Static("/", "public")
	e.GET("/admin/*", func(c *Context) error {
		return ErrForbidden
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.URL.Path = "//admin/private.txt" // httptest.NewRequest would parse `//admin` as a host
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.NotContains(t, rec.Body.String(), "private file")
}

func TestStaticDirectoryHandler_encodedDotsWithPathUnescaping(t *testing.T) {
	// GHSA-3pmx-cf9f-34xr: with EnablePathUnescapingStaticFiles, dot segments created by unescaping must be rejected too.
	fsys := fstest.MapFS{"admin/secret.txt": {Data: []byte("SECRET")}, "x/file.txt": {Data: []byte("x")}}
	for _, u := range []string{"/x/%2e%2e/admin/secret.txt", "/.%2Fadmin/secret.txt", "/x/%252e%252e/admin/secret.txt"} {
		t.Run(u, func(t *testing.T) {
			e := NewWithConfig(Config{EnablePathUnescapingStaticFiles: true})
			e.StaticFS("/", fsys)
			e.GET("/admin/*", func(c *Context) error {
				return ErrForbidden
			})

			req := httptest.NewRequest(http.MethodGet, u, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.NotContains(t, rec.Body.String(), "SECRET")
		})
	}
}

// nonValidatingDirFS is a custom fs.FS that does not enforce fs.ValidPath, so a name with ".." escapes its root. Echo
// must never pass such a name to a user supplied filesystem.
type nonValidatingDirFS struct{ root string }

func (f nonValidatingDirFS) Open(name string) (fs.File, error) {
	// treat a backslash as a separator on every OS, like filepath.Join does on Windows
	return os.Open(filepath.Join(f.root, filepath.FromSlash(strings.ReplaceAll(name, `\`, "/"))))
}

func TestEcho_StaticFS_nonValidatingCustomFSCannotEscapeRoot(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "public"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "public", "index.txt"), []byte("public"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "secret.txt"), []byte("secret"), 0o644))

	for _, unescape := range []bool{false, true} {
		e := NewWithConfig(Config{EnablePathUnescapingStaticFiles: unescape})
		e.StaticFS("/", nonValidatingDirFS{root: filepath.Join(dir, "public")})

		for _, target := range []string{
			"/../secret.txt",
			"/%2e%2e/secret.txt",
			"/..%2fsecret.txt",
			"/sub/../../secret.txt",
			"/..%5csecret.txt",
			"/..%5Csecret.txt",
			"/a%5C..%5C..%5Csecret.txt",
			`/..\secret.txt`,
		} {
			req := httptest.NewRequest(http.MethodGet, target, nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			assert.Equal(t, http.StatusNotFound, rec.Code, "%s unescape=%v", target, unescape)
			assert.NotContains(t, rec.Body.String(), "secret", "%s unescape=%v", target, unescape)
		}

		req := httptest.NewRequest(http.MethodGet, "/index.txt", nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		assert.Equal(t, http.StatusOK, rec.Code)
		assert.Equal(t, "public", rec.Body.String())
	}
}

func TestHasDotOrEmptySegment(t *testing.T) {
	var testCases = []struct {
		path   string
		expect bool
	}{
		{path: "", expect: false},
		{path: "/", expect: false},
		{path: "/index.html", expect: false},
		{path: "/css/app.css", expect: false},
		{path: "/..", expect: true},
		{path: "/a/../b", expect: true},
		{path: "/a/./b", expect: true},
		{path: "/a//b", expect: true},
		{path: `/..\secret.txt`, expect: true},
		{path: `/a\..\b`, expect: true},
		{path: `/.\secret.txt`, expect: true},
		{path: `/\..`, expect: true},
		{path: `/..\`, expect: true},
		{path: `/dir\file.txt`, expect: false},
		{path: "/...", expect: false},
		{path: "/..foo", expect: false},
		{path: `/a\\b`, expect: false},
		{path: "/..%2fsecret.txt", expect: false}, // still encoded, only unsafe once unescaped
	}
	for _, tc := range testCases {
		t.Run(tc.path, func(t *testing.T) {
			assert.Equal(t, tc.expect, hasDotOrEmptySegment(tc.path))
		})
	}
}

func TestEcho_AddParamRouteAfterServing(t *testing.T) {
	var testCases = []struct {
		name   string
		router Router
	}{
		{name: "ok, default router", router: NewRouter(RouterConfig{})},
		{name: "ok, concurrent router", router: NewConcurrentRouter(NewRouter(RouterConfig{}))},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			e := NewWithConfig(Config{Router: tc.router})
			e.GET("/static", func(c *Context) error { return c.String(http.StatusOK, "static") })

			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/static", nil))
			assert.Equal(t, "static", rec.Body.String())

			// the pooled context from the first request has no PathValues capacity for this route. sync.Pool may hand
			// out a new context instead (often under -race); TestDefaultRouter_RouteWithContextCreatedBeforeParamRouteAdded
			// covers the stale context deterministically.
			e.GET("/users/:id", func(c *Context) error { return c.String(http.StatusOK, c.Param("id")) })

			rec = httptest.NewRecorder()
			e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/users/42", nil))
			assert.Equal(t, http.StatusOK, rec.Code)
			assert.Equal(t, "42", rec.Body.String())
		})
	}
}
