package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

func TestOpenDatabase(t *testing.T) {
	t.Run("empty path", func(t *testing.T) {
		app := &app{config: &config{}}
		assert.Error(t, app.openDatabase())
	})

	t.Run("unusable path", func(t *testing.T) {
		blocker := filepath.Join(t.TempDir(), "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		app := &app{config: &config{DBPath: filepath.Join(blocker, "data.db")}}
		assert.Error(t, app.openDatabase())
	})

	t.Run("creates parent directories and schema", func(t *testing.T) {
		app := &app{config: &config{DBPath: filepath.Join(t.TempDir(), "nested", "dir", "data.db")}}
		require.NoError(t, app.openDatabase())
		t.Cleanup(app.shutdown.ShutdownAndWait)

		redirectURL, typ, found := getRedirect(t, app, "source")
		assert.True(t, found)
		assert.Equal(t, "https://github.com/jlelse/GoShort", redirectURL)
		assert.Equal(t, typUrl, typ)
	})

	t.Run("migrations are idempotent", func(t *testing.T) {
		app := testApp(t)
		require.NoError(t, app.insertRedirect("keep-me", "https://example.com", typUrl))

		app.migrateDatabase()

		exists, err := app.slugExists("keep-me")
		require.NoError(t, err)
		assert.True(t, exists)
	})
}

func TestInsertRedirect(t *testing.T) {
	app := testApp(t)

	require.NoError(t, app.insertRedirect("slug1", "https://example.com", typUrl))

	redirectURL, typ, found := getRedirect(t, app, "slug1")
	assert.True(t, found)
	assert.Equal(t, "https://example.com", redirectURL)
	assert.Equal(t, typUrl, typ)
	assert.Equal(t, 0, readHits(t, app, "slug1"))

	conn := takeConn(t, app)
	defer app.dbpool.Put(conn)
	created := 0
	require.NoError(t, sqlitex.Execute(conn, "SELECT COUNT(*) FROM redirect WHERE slug = ? AND created IS NOT NULL", &sqlitex.ExecOptions{
		Args: []any{"slug1"},
		ResultFunc: func(stmt *sqlite.Stmt) error {
			created = stmt.ColumnInt(0)
			return nil
		},
	}))
	assert.Equal(t, 1, created)

	assert.Error(t, app.insertRedirect("slug1", "https://other.example", typUrl), "duplicate slugs must be rejected")
}

func TestDeleteSlug(t *testing.T) {
	app := testApp(t)
	require.NoError(t, app.insertRedirect("delete-me", "https://example.com", typUrl))

	require.NoError(t, app.deleteSlug("delete-me"))

	exists, err := app.slugExists("delete-me")
	require.NoError(t, err)
	assert.False(t, exists)

	assert.NoError(t, app.deleteSlug("does-not-exist"), "deleting unknown slugs is a no-op")
}

func TestUpdateSlug(t *testing.T) {
	app := testApp(t)
	require.NoError(t, app.insertRedirect("update-me", "https://old.example", typUrl))

	require.NoError(t, app.updateSlug(context.Background(), "new text", typText, "update-me"))

	stored, typ, found := getRedirect(t, app, "update-me")
	assert.True(t, found)
	assert.Equal(t, "new text", stored)
	assert.Equal(t, typText, typ)

	assert.NoError(t, app.updateSlug(context.Background(), "unused", typUrl, "does-not-exist"))
}

func TestIncreaseHits(t *testing.T) {
	t.Run("queued hits are persisted", func(t *testing.T) {
		app := testApp(t)
		initial := readHits(t, app, "source")

		for range 10 {
			app.increaseHits("source")
		}

		waitForHits(t, app, "source", initial+10, 2*time.Second)
		assert.Equal(t, initial+10, readHits(t, app, "source"))
	})

	t.Run("fallback persists hits when channel cannot accept", func(t *testing.T) {
		shared := testApp(t)
		initial := readHits(t, shared, "source")

		// Unbuffered channel without a consumer forces the asynchronous fallback path.
		bare := &app{config: shared.config, dbpool: shared.dbpool, hitsChan: make(chan string)}
		bare.increaseHits("source")

		waitForHits(t, shared, "source", initial+1, 2*time.Second)
		assert.Equal(t, initial+1, readHits(t, shared, "source"))
	})

	t.Run("ignores hits once shutdown started", func(t *testing.T) {
		shared := testApp(t)
		initial := readHits(t, shared, "source")

		closed := &app{config: shared.config, dbpool: shared.dbpool, hitsChan: make(chan string), hitsClosed: true}
		closed.increaseHits("source")

		assert.Equal(t, initial, readHits(t, shared, "source"))
	})
}
