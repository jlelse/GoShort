package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

const (
	testPassword = "secret"
	testShortURL = "https://short.example.com"
)

// TestMain doubles as the entry point for subprocess tests of main().
func TestMain(m *testing.M) {
	if os.Getenv("GOSHORT_RUN_MAIN") == "1" {
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func testApp(t *testing.T) *app {
	t.Helper()
	app := &app{
		config: &config{
			DBPath:     filepath.Join(t.TempDir(), "data.db"),
			Password:   testPassword,
			ShortUrl:   testShortURL,
			DefaultUrl: "https://default.example.com",
		},
	}
	require.NoError(t, app.openDatabase())
	t.Cleanup(app.shutdown.ShutdownAndWait)
	return app
}

// doRequest serves a request against the router. A non-empty form is sent as
// application/x-www-form-urlencoded body; modify callbacks can adjust the request.
func doRequest(t *testing.T, router http.Handler, method, target, formBody string, modify ...func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if formBody != "" {
		body = strings.NewReader(formBody)
	}
	req := httptest.NewRequest(method, target, body)
	if formBody != "" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, fn := range modify {
		fn(req)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	return w
}

func doAuthRequest(t *testing.T, router http.Handler, method, target, formBody string) *httptest.ResponseRecorder {
	t.Helper()
	return doRequest(t, router, method, target, formBody, func(r *http.Request) {
		r.SetBasicAuth("goshort", testPassword)
	})
}

// takeConn borrows a connection from the pool; callers must put it back.
func takeConn(t *testing.T, app *app) *sqlite.Conn {
	t.Helper()
	conn, err := app.dbpool.Take(context.Background())
	require.NoError(t, err)
	return conn
}

func getRedirect(t *testing.T, app *app, slug string) (redirectURL, typ string, found bool) {
	t.Helper()
	conn := takeConn(t, app)
	defer app.dbpool.Put(conn)
	require.NoError(t, sqlitex.Execute(conn, "SELECT url, type FROM redirect WHERE slug = ?", &sqlitex.ExecOptions{
		Args: []any{slug},
		ResultFunc: func(stmt *sqlite.Stmt) error {
			redirectURL = stmt.ColumnText(0)
			typ = stmt.ColumnText(1)
			found = true
			return nil
		},
	}))
	return redirectURL, typ, found
}

func countRedirects(t *testing.T, app *app, where string, args ...any) int {
	t.Helper()
	conn := takeConn(t, app)
	defer app.dbpool.Put(conn)
	count := 0
	require.NoError(t, sqlitex.Execute(conn, "SELECT COUNT(*) FROM redirect "+where, &sqlitex.ExecOptions{
		Args: args,
		ResultFunc: func(stmt *sqlite.Stmt) error {
			count = stmt.ColumnInt(0)
			return nil
		},
	}))
	return count
}

func readHits(t *testing.T, app *app, slug string) int {
	t.Helper()
	conn := takeConn(t, app)
	defer app.dbpool.Put(conn)
	hits := -1
	require.NoError(t, sqlitex.Execute(conn, "SELECT hits FROM redirect WHERE slug = ?", &sqlitex.ExecOptions{
		Args: []any{slug},
		ResultFunc: func(stmt *sqlite.Stmt) error {
			hits = stmt.ColumnInt(0)
			return nil
		},
	}))
	require.NotEqual(t, -1, hits, "slug %q not found", slug)
	return hits
}

func waitForHits(t *testing.T, app *app, slug string, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		got := readHits(t, app, slug)
		if got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for hits of %q: got %d, want at least %d", slug, got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func slugFromShortURL(t *testing.T, body string) string {
	t.Helper()
	require.True(t, strings.HasPrefix(body, testShortURL+"/"), "unexpected shortened url %q", body)
	return strings.TrimPrefix(body, testShortURL+"/")
}

func TestGenerateSlug(t *testing.T) {
	slug := generateSlug()
	assert.Len(t, slug, 6)
	for _, c := range slug {
		assert.True(t, strings.ContainsRune("0123456789abcdefghijklmnopqrstuvwxyz", c), "unexpected character %q", c)
	}
	assert.NotEqual(t, slug, generateSlug())
}

func TestShortenHandler(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	t.Run("missing url", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/s", "slug=foo")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "url parameter not set")
	})

	t.Run("generates slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/s", "url=https%3A%2F%2Fexample.org%2Flong")
		require.Equal(t, http.StatusCreated, w.Code)
		slug := slugFromShortURL(t, w.Body.String())
		assert.Len(t, slug, 6)

		redirectURL, typ, found := getRedirect(t, app, slug)
		assert.True(t, found)
		assert.Equal(t, "https://example.org/long", redirectURL)
		assert.Equal(t, typUrl, typ)
	})

	t.Run("reuses slug for existing url", func(t *testing.T) {
		first := doAuthRequest(t, router, http.MethodPost, "/s", "url=https%3A%2F%2Fexample.org%2Freuse")
		require.Equal(t, http.StatusCreated, first.Code)

		second := doAuthRequest(t, router, http.MethodPost, "/s", "url=https%3A%2F%2Fexample.org%2Freuse")
		assert.Equal(t, http.StatusOK, second.Code)
		assert.Equal(t, first.Body.String(), second.Body.String())
		assert.Equal(t, 1, countRedirects(t, app, "WHERE url = ?", "https://example.org/reuse"))
	})

	t.Run("manual slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/s", "url=https%3A%2F%2Fexample.org%2Fmanual&slug=manual-slug")
		require.Equal(t, http.StatusCreated, w.Code)
		assert.Equal(t, testShortURL+"/manual-slug", w.Body.String())

		redirectURL, typ, found := getRedirect(t, app, "manual-slug")
		assert.True(t, found)
		assert.Equal(t, "https://example.org/manual", redirectURL)
		assert.Equal(t, typUrl, typ)
	})

	t.Run("manual slug already in use", func(t *testing.T) {
		exists, err := app.slugExists("manual-slug")
		require.NoError(t, err)
		if !exists {
			require.NoError(t, app.insertRedirect("manual-slug", "https://example.org/existing", typUrl))
		}
		w := doAuthRequest(t, router, http.MethodPost, "/s", "url=https%3A%2F%2Fexample.org%2Fother&slug=manual-slug")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "slug already in use")
	})
}

func TestShortenTextHandler(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	t.Run("missing text", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/t", "slug=foo")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "text parameter not set")
	})

	t.Run("generates slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/t", "text=Hello+world")
		require.Equal(t, http.StatusCreated, w.Code)
		slug := slugFromShortURL(t, w.Body.String())
		assert.Len(t, slug, 6)

		stored, typ, found := getRedirect(t, app, slug)
		assert.True(t, found)
		assert.Equal(t, "Hello world", stored)
		assert.Equal(t, typText, typ)
	})

	t.Run("reuses slug for existing text", func(t *testing.T) {
		first := doAuthRequest(t, router, http.MethodPost, "/t", "text=Deduplicate+me")
		require.Equal(t, http.StatusCreated, first.Code)

		second := doAuthRequest(t, router, http.MethodPost, "/t", "text=Deduplicate+me")
		assert.Equal(t, http.StatusOK, second.Code)
		assert.Equal(t, first.Body.String(), second.Body.String())
		assert.Equal(t, 1, countRedirects(t, app, "WHERE url = ? AND type = ?", "Deduplicate me", typText))
	})

	t.Run("manual slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/t", "text=stored+text&slug=manual-text")
		require.Equal(t, http.StatusCreated, w.Code)
		assert.Equal(t, testShortURL+"/manual-text", w.Body.String())

		stored, typ, found := getRedirect(t, app, "manual-text")
		assert.True(t, found)
		assert.Equal(t, "stored text", stored)
		assert.Equal(t, typText, typ)
	})

	t.Run("manual slug already in use", func(t *testing.T) {
		exists, err := app.slugExists("manual-text")
		require.NoError(t, err)
		if !exists {
			require.NoError(t, app.insertRedirect("manual-text", "existing text", typText))
		}
		w := doAuthRequest(t, router, http.MethodPost, "/t", "text=another+text&slug=manual-text")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "slug already in use")
	})

	t.Run("does not reuse url redirect for text with same value", func(t *testing.T) {
		require.NoError(t, app.insertRedirect("url-entry", "same value", typUrl))

		w := doAuthRequest(t, router, http.MethodPost, "/t", "text=same+value")
		require.Equal(t, http.StatusCreated, w.Code)
		slug := slugFromShortURL(t, w.Body.String())
		assert.NotEqual(t, "url-entry", slug)

		stored, typ, found := getRedirect(t, app, slug)
		assert.True(t, found)
		assert.Equal(t, "same value", stored)
		assert.Equal(t, typText, typ)
	})
}

func TestUpdateHandler(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()
	require.NoError(t, app.insertRedirect("upd1", "https://old.example", typUrl))
	require.NoError(t, app.insertRedirect("upd2", "https://old2.example", typUrl))

	t.Run("missing slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/u", "new=https%3A%2F%2Fnew.example")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "Specify the slug to update")
	})

	t.Run("missing new value", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/u", "slug=upd1")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "Specify the new URL")
	})

	t.Run("unknown slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/u", "slug=missing&new=value")
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("updates url", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/u", "slug=upd1&new=https%3A%2F%2Fnew.example")
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Equal(t, "Slug updated", w.Body.String())

		redirectURL, typ, found := getRedirect(t, app, "upd1")
		assert.True(t, found)
		assert.Equal(t, "https://new.example", redirectURL)
		assert.Equal(t, typUrl, typ)
	})

	t.Run("updates type to text", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/u", "slug=upd2&type=text&new=plain+text")
		assert.Equal(t, http.StatusAccepted, w.Code)

		stored, typ, found := getRedirect(t, app, "upd2")
		assert.True(t, found)
		assert.Equal(t, "plain text", stored)
		assert.Equal(t, typText, typ)
	})
}

func TestDeleteHandler(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()
	require.NoError(t, app.insertRedirect("delete-me", "https://example.com", typUrl))

	t.Run("missing slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/d", "")
		assert.Equal(t, http.StatusBadRequest, w.Code)
		assert.Contains(t, w.Body.String(), "Specify the slug to delete")
	})

	t.Run("unknown slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/d", "slug=missing")
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("deletes slug", func(t *testing.T) {
		w := doAuthRequest(t, router, http.MethodPost, "/d", "slug=delete-me")
		assert.Equal(t, http.StatusAccepted, w.Code)
		assert.Equal(t, "Slug deleted", w.Body.String())

		exists, err := app.slugExists("delete-me")
		require.NoError(t, err)
		assert.False(t, exists)
	})
}

func TestFormHandlers(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	tests := []struct {
		name     string
		target   string
		contains []string
	}{
		{
			name:   "shorten url form is empty",
			target: "/s",
			contains: []string{
				"<title>Shorten URL</title>",
				"<form action=s method=post>",
				`name=url placeholder=url value=""`,
				`name=slug placeholder=slug value=""`,
			},
		},
		{
			name:   "shorten url form is prefilled",
			target: "/s?url=https%3A%2F%2Fexample.org&slug=abc",
			contains: []string{
				"<title>Shorten URL</title>",
				`name=url placeholder=url value="https://example.org"`,
				`name=slug placeholder=slug value="abc"`,
			},
		},
		{
			name:   "shorten text form is prefilled",
			target: "/t?slug=abc&text=hello",
			contains: []string{
				"<title>Save text</title>",
				"<form action=t method=post>",
				`name=slug placeholder=slug value="abc"`,
				"<textarea name=text placeholder=text>hello</textarea>",
			},
		},
		{
			name:   "update url form is prefilled",
			target: "/u?slug=abc&new=https%3A%2F%2Fnew.example",
			contains: []string{
				"<title>Update short link</title>",
				"<form action=u method=post>",
				`name=slug placeholder=slug value="abc"`,
				`name=type placeholder=type value="url"`,
				`name=new placeholder=new value="https://new.example"`,
			},
		},
		{
			name:   "update text form is prefilled",
			target: "/ut?slug=abc&new=hi",
			contains: []string{
				"<title>Update text</title>",
				"<form action=u method=post>",
				`name=slug placeholder=slug value="abc"`,
				`name=type placeholder=type value="text"`,
				"<textarea name=new placeholder=new>hi</textarea>",
			},
		},
		{
			name:   "delete form is prefilled",
			target: "/d?slug=abc",
			contains: []string{
				"<title>Delete short link</title>",
				"<form action=d method=post>",
				`name=slug placeholder=slug value="abc"`,
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := doAuthRequest(t, router, http.MethodGet, tc.target, "")
			require.Equal(t, http.StatusOK, w.Code)
			body := w.Body.String()
			for _, s := range tc.contains {
				assert.Contains(t, body, s)
			}
		})
	}
}

type failingWriter struct {
	header http.Header
	status int
}

func (w *failingWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *failingWriter) WriteHeader(status int) {
	w.status = status
}

func (w *failingWriter) Write([]byte) (int, error) {
	return 0, errors.New("write failed")
}

func TestFormHandlersTemplateError(t *testing.T) {
	tests := map[string]http.HandlerFunc{
		"shorten url form":  shortenFormHandler,
		"shorten text form": shortenTextFormHandler,
		"update url form":   updateFormHandler,
		"update text form":  updateTextFormHandler,
		"delete form":       deleteFormHandler,
	}
	for name, handler := range tests {
		t.Run(name, func(t *testing.T) {
			w := &failingWriter{}
			handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
			assert.Equal(t, http.StatusInternalServerError, w.status)
		})
	}
}

func TestShortenedURLHandler(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()
	require.NoError(t, app.insertRedirect("customurl", "https://example.net", typUrl))
	require.NoError(t, app.insertRedirect("customtext", "Hello!", typText))

	t.Run("redirects built-in source slug", func(t *testing.T) {
		w := doRequest(t, router, http.MethodGet, "/source", "")
		assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		assert.Equal(t, "https://github.com/jlelse/GoShort", w.Header().Get("Location"))
	})

	t.Run("redirects custom url", func(t *testing.T) {
		w := doRequest(t, router, http.MethodGet, "/customurl", "")
		assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		assert.Equal(t, "https://example.net", w.Header().Get("Location"))
	})

	t.Run("returns text inline", func(t *testing.T) {
		w := doRequest(t, router, http.MethodGet, "/customtext", "")
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Equal(t, "Hello!", w.Body.String())
	})

	t.Run("unknown slug returns not found", func(t *testing.T) {
		w := doRequest(t, router, http.MethodGet, "/does-not-exist", "")
		assert.Equal(t, http.StatusNotFound, w.Code)
	})

	t.Run("root redirects to default url", func(t *testing.T) {
		w := doRequest(t, router, http.MethodGet, "/", "")
		assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		assert.Equal(t, "https://default.example.com", w.Header().Get("Location"))
	})

	t.Run("head request returns redirect without body", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/customurl", nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		assert.Empty(t, w.Body.String())
	})
}

func TestListSorting(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	now := time.Now().Unix()
	seed := []struct {
		slug, url string
		hits      int
		age       int64
	}{
		{"a", "https://a.example", 10, 300},
		{"m", "https://m.example", 5, 100},
		{"z", "https://z.example", 50, 10},
	}
	for _, s := range seed {
		require.NoError(t, app.insertRedirect(s.slug, s.url, typUrl))
		conn := takeConn(t, app)
		func() {
			defer app.dbpool.Put(conn)
			require.NoError(t, sqlitex.Execute(conn, "UPDATE redirect SET created = ?, hits = ? WHERE slug = ?", &sqlitex.ExecOptions{
				Args: []any{now - s.age, s.hits, s.slug},
			}))
		}()
	}

	slugCell := func(slug string) string { return `title="` + slug + `">` + slug + `</td>` }
	urlCell := func(u string) string { return `title="` + u + `">` + u + `</td>` }

	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"default sorts by created desc", "", []string{slugCell("z"), slugCell("m"), slugCell("a")}},
		{"sort slug asc", "sort=slug", []string{slugCell("a"), slugCell("m"), slugCell("z")}},
		{"sort slug desc", "sort=slug&dir=desc", []string{slugCell("z"), slugCell("m"), slugCell("a")}},
		{"sort hits desc by default", "sort=hits", []string{slugCell("z"), slugCell("a"), slugCell("m")}},
		{"sort hits asc", "sort=hits&dir=asc", []string{slugCell("m"), slugCell("a"), slugCell("z")}},
		{"sort url asc", "sort=url", []string{urlCell("https://a.example"), urlCell("https://m.example"), urlCell("https://z.example")}},
		{"sort url desc", "sort=url&dir=desc", []string{urlCell("https://z.example"), urlCell("https://m.example"), urlCell("https://a.example")}},
		{"unknown sort falls back to created desc", "sort=unknown", []string{slugCell("z"), slugCell("m"), slugCell("a")}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			target := "/l"
			if tc.query != "" {
				target += "?" + tc.query
			}
			w := doAuthRequest(t, router, http.MethodGet, target, "")
			require.Equal(t, http.StatusOK, w.Code)

			body := w.Body.String()
			positions := make([]int, len(tc.want))
			for i, s := range tc.want {
				positions[i] = strings.Index(body, s)
				require.NotEqual(t, -1, positions[i], "missing %q in list", s)
			}
			for i := 1; i < len(positions); i++ {
				assert.Less(t, positions[i-1], positions[i], "unexpected order of %q", tc.want)
			}
		})
	}
}

func TestListHandlerUI(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()
	require.NoError(t, app.insertRedirect("x", "https://x.example", typUrl))
	require.NoError(t, app.insertRedirect("xtext", "Some text", typText))

	list := func(t *testing.T, query string) string {
		t.Helper()
		w := doAuthRequest(t, router, http.MethodGet, "/l"+query, "")
		require.Equal(t, http.StatusOK, w.Code)
		return w.Body.String()
	}

	t.Run("default view", func(t *testing.T) {
		body := list(t, "")
		assert.Contains(t, body, `<th>Actions</th>`)
		assert.Contains(t, body, `<a href="/l?sort=slug&dir=asc">Slug</a>`)
		assert.Contains(t, body, `<a href="/l?sort=hits&dir=desc">Hits</a>`)
		assert.Contains(t, body, `<a href="/l?sort=url&dir=asc">URL</a>`)

		// copy link and actions for url entries
		assert.Contains(t, body, `short.example.com\/x`)
		assert.Contains(t, body, `onclick="copyText('`)
		assert.Contains(t, body, `href="/u?slug=x&new=https%3a%2f%2fx.example"`)
		assert.Contains(t, body, `href="/d?slug=x"`)

		// text entries link to the text update form
		assert.Contains(t, body, `href="/ut?slug=xtext&new=Some%20text"`)
	})

	t.Run("sort indicator and toggle", func(t *testing.T) {
		body := list(t, "?sort=slug")
		assert.Contains(t, body, "Slug ↑")
		assert.Contains(t, body, `href="/l?sort=slug&dir=desc"`)

		body = list(t, "?sort=hits")
		assert.Contains(t, body, "Hits ↓")
		assert.Contains(t, body, `href="/l?sort=hits&dir=asc"`)

		body = list(t, "?sort=url&dir=desc")
		assert.Contains(t, body, "URL ↓")
		assert.Contains(t, body, `href="/l?sort=url&dir=asc"`)
	})
}

func TestHitsAggregator(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	initial := readHits(t, app, "source")
	count := 200
	for range count {
		w := doRequest(t, router, http.MethodGet, "/source", "")
		require.Equal(t, http.StatusTemporaryRedirect, w.Code)
	}

	waitForHits(t, app, "source", initial+count, 2*time.Second)
	assert.Equal(t, initial+count, readHits(t, app, "source"))
}

func TestHitsFlushThreshold(t *testing.T) {
	app := testApp(t)

	const batch = 501
	slugs := make([]string, batch)
	conn := takeConn(t, app)
	defer app.dbpool.Put(conn)
	require.NoError(t, sqlitex.ExecuteTransient(conn, "BEGIN", nil))
	for i := range batch {
		slugs[i] = fmt.Sprintf("flush-%d", i)
		require.NoError(t, sqlitex.Execute(conn, "INSERT INTO redirect (slug, url, type, created) VALUES (?, ?, ?, strftime('%s','now'))", &sqlitex.ExecOptions{
			Args: []any{slugs[i], fmt.Sprintf("https://example.com/%d", i), typUrl},
		}))
	}
	require.NoError(t, sqlitex.ExecuteTransient(conn, "COMMIT", nil))
	for _, slug := range slugs {
		app.hitsChan <- slug
	}

	// More than 500 distinct slugs in one batch trigger an immediate flush.
	waitForHits(t, app, slugs[0], 1, 2*time.Second)
	waitForHits(t, app, slugs[batch-1], 1, 2*time.Second)
	assert.Equal(t, 1, readHits(t, app, slugs[0]))
	assert.Equal(t, 1, readHits(t, app, slugs[batch-1]))
}

func TestHitsNoDrop(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	initial := readHits(t, app, "source")
	count := 1500
	var wg sync.WaitGroup
	wg.Add(count)
	for range count {
		go func() {
			defer wg.Done()
			w := doRequest(t, router, http.MethodGet, "/source", "")
			assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		}()
	}
	wg.Wait()

	waitForHits(t, app, "source", initial+count, 3*time.Second)
	assert.Equal(t, initial+count, readHits(t, app, "source"))
}

func TestShutdownNoDeadlock(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()

	count := 500
	var wg sync.WaitGroup
	wg.Add(count)
	for range count {
		go func() {
			defer wg.Done()
			w := doRequest(t, router, http.MethodGet, "/source", "")
			assert.Equal(t, http.StatusTemporaryRedirect, w.Code)
		}()
	}
	wg.Wait()

	done := make(chan struct{})
	go func() {
		app.shutdown.ShutdownAndWait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown did not complete in time (possible deadlock)")
	}
}

func TestCheckPassword(t *testing.T) {
	a := testApp(t)

	tests := []struct {
		name string
		req  func() *http.Request
		want bool
	}{
		{
			name: "matching basic auth",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
				r.SetBasicAuth("goshort", testPassword)
				return r
			},
			want: true,
		},
		{
			name: "wrong basic auth",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
				r.SetBasicAuth("goshort", "wrong")
				return r
			},
			want: false,
		},
		{
			name: "matching query parameter",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "http://example.com/?password="+testPassword, nil)
			},
			want: true,
		},
		{
			name: "wrong query parameter",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "http://example.com/?password=wrong", nil)
			},
			want: false,
		},
		{
			name: "no credentials",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
			},
			want: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, a.checkPassword(tc.req()))
		})
	}

	t.Run("no password configured rejects everything", func(t *testing.T) {
		openApp := &app{config: &config{}}
		req := httptest.NewRequest(http.MethodGet, "http://example.com/", nil)
		req.SetBasicAuth("goshort", "")
		assert.False(t, openApp.checkPassword(req))
	})
}

func TestLoginMiddleware(t *testing.T) {
	app := testApp(t)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	handler := app.loginMiddleware(next)

	tests := []struct {
		name       string
		req        func() *http.Request
		wantStatus int
	}{
		{
			name: "allows basic auth",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "http://example.com/l", nil)
				r.SetBasicAuth("goshort", testPassword)
				return r
			},
			wantStatus: http.StatusTeapot,
		},
		{
			name: "allows query password",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "http://example.com/l?password="+testPassword, nil)
			},
			wantStatus: http.StatusTeapot,
		},
		{
			name: "rejects missing credentials",
			req: func() *http.Request {
				return httptest.NewRequest(http.MethodGet, "http://example.com/l", nil)
			},
			wantStatus: http.StatusUnauthorized,
		},
		{
			name: "rejects wrong credentials",
			req: func() *http.Request {
				r := httptest.NewRequest(http.MethodGet, "http://example.com/l", nil)
				r.SetBasicAuth("goshort", "wrong")
				return r
			},
			wantStatus: http.StatusUnauthorized,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, tc.req())
			assert.Equal(t, tc.wantStatus, w.Code)
			if tc.wantStatus == http.StatusUnauthorized {
				assert.Equal(t, `Basic realm="Please enter a password!"`, w.Header().Get("WWW-Authenticate"))
			}
		})
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func writeMainConfig(t *testing.T, yaml string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0o600))
	return dir
}

func mainCommand(dir string) *exec.Cmd {
	cmd := exec.Command(os.Args[0])
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOSHORT_RUN_MAIN=1")
	return cmd
}

func runMainExpectFailure(t *testing.T, configYAML string) (int, string) {
	t.Helper()
	cmd := mainCommand(writeMainConfig(t, configYAML))
	out, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "expected main to exit with an error, output: %s", out)
	return exitErr.ExitCode(), string(out)
}

func assertShutdownLogOrder(t *testing.T, out string) {
	t.Helper()
	stopped := strings.Index(out, "Stopped server")
	closed := strings.Index(out, "Closed database")
	require.NotEqual(t, -1, stopped, "missing \"Stopped server\" log\n%s", out)
	require.NotEqual(t, -1, closed, "missing \"Closed database\" log\n%s", out)
	assert.Less(t, stopped, closed, "server must stop before the database closes")
}

func TestMainConfigErrors(t *testing.T) {
	tests := []struct {
		name        string
		config      string
		wantMessage string
	}{
		{
			name:        "missing authentication",
			config:      "shortUrl: http://s.example\ndefaultUrl: http://d.example\n",
			wantMessage: "No authentication configured",
		},
		{
			name:        "missing short url",
			config:      "password: p\ndefaultUrl: http://d.example\n",
			wantMessage: "No short URL",
		},
		{
			name:        "missing default url",
			config:      "password: p\nshortUrl: http://s.example\n",
			wantMessage: "No default URL",
		},
		{
			name: "unreachable oidc issuer",
			config: "password: p\nshortUrl: http://s.example\ndefaultUrl: http://d.example\n" +
				"oidc:\n  issuer: http://127.0.0.1:1\n  clientId: test\n  redirectUrl: http://s.example/oidc/callback\n",
			wantMessage: "Failed to initialize OIDC",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, out := runMainExpectFailure(t, tc.config)
			assert.Equal(t, 1, code)
			assert.Contains(t, out, tc.wantMessage)
		})
	}

	t.Run("unusable database path", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		config := fmt.Sprintf("password: p\nshortUrl: http://s.example\ndefaultUrl: http://d.example\ndbPath: %s\n", filepath.Join(blocker, "data.db"))
		code, out := runMainExpectFailure(t, config)
		assert.Equal(t, 1, code)
		assert.Contains(t, out, "Error opening database")
	})
}

func waitForServer(t *testing.T, cmd *exec.Cmd, baseURL string, output *lockedBuffer) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	client := &http.Client{
		Timeout:   time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-done:
			t.Fatalf("server exited early: %v\n%s", err, output.String())
		default:
		}
		resp, err := client.Get(baseURL + "/")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			return done
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = cmd.Process.Kill()
	<-done
	t.Fatalf("server did not start in time\n%s", output.String())
	return nil
}

func TestMainServerLifecycle(t *testing.T) {
	port := freePort(t)
	config := fmt.Sprintf("port: %d\ndbPath: %s\npassword: test\nshortUrl: http://short.example.com\ndefaultUrl: http://default.example.com\n",
		port, filepath.Join(t.TempDir(), "data.db"))
	cmd := mainCommand(writeMainConfig(t, config))
	output := &lockedBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	done := waitForServer(t, cmd, baseURL, output)

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(baseURL + "/")
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	assert.Equal(t, "http://default.example.com", resp.Header.Get("Location"))

	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not shut down in time\n%s", output.String())
	}

	out := output.String()
	assert.Contains(t, out, fmt.Sprintf("Listening to :%d", port))
	assertShutdownLogOrder(t, out)
}

func TestMainWithOIDC(t *testing.T) {
	fake := newFakeOIDCProvider(t)
	port := freePort(t)
	config := fmt.Sprintf(`port: %d
dbPath: %s
password: test
shortUrl: http://short.example.com/
defaultUrl: http://default.example.com
oidc:
  issuer: %s
  clientId: %s
  clientSecret: secret
`, port, filepath.Join(t.TempDir(), "data.db"), fake.server.URL, fake.clientID)
	cmd := mainCommand(writeMainConfig(t, config))
	output := &lockedBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})

	baseURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	done := waitForServer(t, cmd, baseURL, output)

	client := &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Get(baseURL + "/l")
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/oidc/login?redirect=%2Fl", resp.Header.Get("Location"))

	loginResp, err := client.Get(baseURL + resp.Header.Get("Location"))
	require.NoError(t, err)
	_, _ = io.Copy(io.Discard, loginResp.Body)
	_ = loginResp.Body.Close()
	require.Equal(t, http.StatusSeeOther, loginResp.StatusCode)
	authURL, err := url.Parse(loginResp.Header.Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "http://short.example.com/oidc/callback", authURL.Query().Get("redirect_uri"))

	require.NoError(t, cmd.Process.Signal(os.Interrupt))
	select {
	case err := <-done:
		assert.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatalf("server did not shut down in time\n%s", output.String())
	}
	assertShutdownLogOrder(t, output.String())
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func hitsFromDatabaseFile(t *testing.T, dbPath, slug string) int {
	t.Helper()
	pool, err := sqlitex.NewPool(dbPath, sqlitex.PoolOptions{Flags: sqlite.OpenReadWrite})
	require.NoError(t, err)
	defer pool.Close()
	conn, err := pool.Take(context.Background())
	require.NoError(t, err)
	defer pool.Put(conn)
	hits := -1
	require.NoError(t, sqlitex.Execute(conn, "SELECT hits FROM redirect WHERE slug = ?", &sqlitex.ExecOptions{
		Args: []any{slug},
		ResultFunc: func(stmt *sqlite.Stmt) error {
			hits = stmt.ColumnInt(0)
			return nil
		},
	}))
	require.NotEqual(t, -1, hits)
	return hits
}

func TestShutdownDrainsRequestsAndFlushesHits(t *testing.T) {
	app := testApp(t)
	router := app.initRouter()
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("slow") == "1" {
			close(requestStarted)
			<-releaseRequest
		}
		router.ServeHTTP(w, r)
	})
	httpServer := &http.Server{Handler: handler}
	app.serverMu.Lock()
	app.httpServer = httpServer
	app.serverMu.Unlock()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = httpServer.Serve(listener) }()

	initial := readHits(t, app, "source")
	baseURL := "http://" + listener.Addr().String()
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	responseCh := make(chan *http.Response, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := client.Get(baseURL + "/source?slow=1")
		if err != nil {
			errCh <- err
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		responseCh <- resp
	}()

	select {
	case <-requestStarted:
	case err := <-errCh:
		t.Fatalf("request failed before reaching handler: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("request did not reach handler in time")
	}

	shutdownDone := make(chan struct{})
	go func() {
		app.shutdown.ShutdownAndWait()
		close(shutdownDone)
	}()

	// Wait until the shutdown has closed the listener while the request is still held.
	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, dialErr := net.DialTimeout("tcp", listener.Addr().String(), 50*time.Millisecond)
		if dialErr != nil {
			break
		}
		_ = conn.Close()
		require.False(t, time.Now().After(deadline), "listener did not close during shutdown")
		time.Sleep(5 * time.Millisecond)
	}

	// Let the in-flight request finish while shutdown is draining.
	close(releaseRequest)

	select {
	case err := <-errCh:
		t.Fatalf("in-flight request failed during shutdown: %v", err)
	case resp := <-responseCh:
		assert.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish")
	}

	select {
	case <-shutdownDone:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}

	persisted := hitsFromDatabaseFile(t, app.config.DBPath, "source")
	assert.Equal(t, initial+1, persisted, "hits of the drained request must be flushed before the database closes")
}
