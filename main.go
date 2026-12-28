package main

import (
	"context"
	"fmt"
	"html"
	"html/template"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	gsd "git.jlel.se/jlelse/go-shutdowner"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/spf13/viper"
	"zombiezen.com/go/sqlite"
	"zombiezen.com/go/sqlite/sqlitex"
)

type app struct {
	config     *config
	dbpool     *sqlitex.Pool
	oidc       *oidcProvider
	write      sync.Mutex
	shutdown   gsd.Shutdowner
	serverMu   sync.Mutex
	httpServer *http.Server // guarded by serverMu
	// hits aggregation
	hitsChan   chan string
	hitsWG     sync.WaitGroup
	hitsMu     sync.RWMutex
	hitsClosed bool
}

type config struct {
	Port       int        `mapstructure:"port"`
	DBPath     string     `mapstructure:"dbPath"`
	Password   string     `mapstructure:"password"`
	OIDC       oidcConfig `mapstructure:"oidc"`
	ShortUrl   string     `mapstructure:"shortUrl"`
	DefaultUrl string     `mapstructure:"defaultUrl"`
}

func (a *app) initRouter() (router *chi.Mux) {
	router = chi.NewMux()
	router.Use(middleware.GetHead)
	router.Group(func(r chi.Router) {
		r.Use(a.loginMiddleware)
		r.Get("/s", shortenFormHandler)
		r.Post("/s", a.shortenHandler)
		r.Get("/t", shortenTextFormHandler)
		r.Post("/t", a.shortenTextHandler)
		r.Get("/u", updateFormHandler)
		r.Get("/ut", updateTextFormHandler)
		r.Post("/u", a.updateHandler)
		r.Get("/d", deleteFormHandler)
		r.Post("/d", a.deleteHandler)
		r.Get("/l", a.listHandler)
	})
	if a.oidc != nil {
		router.Get("/oidc/login", a.oidcLoginHandler)
		router.Get("/oidc/callback", a.oidcCallbackHandler)
	}
	router.Get("/{slug}", a.shortenedURLHandler)
	router.Get("/", a.defaultURLRedirectHandler)
	return
}

func main() {
	viper.SetDefault("dbPath", "data/goshort.db")
	viper.SetDefault("port", 8080)

	viper.SetConfigName("config")
	viper.AddConfigPath("./config")
	viper.AddConfigPath(".")
	_ = viper.ReadInConfig()

	if !viper.IsSet("password") && !viper.IsSet("oidc.issuer") {
		log.Fatal("No authentication configured. Set password or oidc.issuer.")
		return
	}
	if !viper.IsSet("shortUrl") {
		log.Fatal("No short URL (shortUrl) is configured.")
		return
	}
	if !viper.IsSet("defaultUrl") {
		log.Fatal("No default URL (defaultUrl) is configured.")
		return
	}

	app := &app{}

	app.config = &config{}
	err := viper.Unmarshal(app.config)
	if err != nil {
		log.Fatal("Failed to unmarshal config:", err.Error())
		return
	}

	if app.config.OIDC.Issuer != "" {
		if app.config.OIDC.RedirectURL == "" {
			app.config.OIDC.RedirectURL = strings.TrimSuffix(app.config.ShortUrl, "/") + "/oidc/callback"
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		app.oidc, err = newOIDCProvider(ctx, app.config.OIDC)
		cancel()
		if err != nil {
			log.Println("Failed to initialize OIDC:", err.Error())
			app.shutdown.ShutdownAndWait()
			os.Exit(1)
			return
		}
	}

	err = app.openDatabase()
	if err != nil {
		log.Println("Error opening database:", err.Error())
		app.shutdown.ShutdownAndWait()
		os.Exit(1)
		return
	}

	httpServer := &http.Server{
		Addr:         ":" + strconv.Itoa(app.config.Port),
		Handler:      app.initRouter(),
		ReadTimeout:  5 * time.Minute,
		WriteTimeout: 5 * time.Minute,
	}
	app.serverMu.Lock()
	app.httpServer = httpServer
	app.serverMu.Unlock()
	go func() {
		fmt.Println("Listening to " + httpServer.Addr)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Println("Failed to start HTTP server:", err.Error())
		}
	}()

	app.shutdown.Wait()
}

func (a *app) loginMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.checkPassword(r) || (a.oidc != nil && a.oidc.validSession(r)) {
			next.ServeHTTP(w, r)
			return
		}
		if a.oidc != nil && !a.passwordAttempted(r) {
			http.Redirect(w, r, a.oidcLoginURL(r.URL.RequestURI()), http.StatusSeeOther)
			return
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="Please enter a password!"`)
		http.Error(w, "Not authenticated", http.StatusUnauthorized)
	})
}

func shortenFormHandler(w http.ResponseWriter, r *http.Request) {
	if err := generateURLForm(w, "Shorten URL", "s", [][]string{{"url", r.FormValue("url")}, {"slug", r.FormValue("slug")}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func updateFormHandler(w http.ResponseWriter, r *http.Request) {
	if err := generateURLForm(w, "Update short link", "u", [][]string{{"slug", r.FormValue("slug")}, {"type", "url"}, {"new", r.FormValue("new")}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func updateTextFormHandler(w http.ResponseWriter, r *http.Request) {
	if err := generateTextForm(w, "Update text", "u", [][]string{{"slug", r.FormValue("slug")}, {"type", "text"}}, [][]string{{"new", r.FormValue("new")}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func deleteFormHandler(w http.ResponseWriter, r *http.Request) {
	if err := generateURLForm(w, "Delete short link", "d", [][]string{{"slug", r.FormValue("slug")}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func shortenTextFormHandler(w http.ResponseWriter, r *http.Request) {
	if err := generateTextForm(w, "Save text", "t", [][]string{{"slug", r.FormValue("slug")}}, [][]string{{"text", r.FormValue("text")}}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
	}
}

func generateURLForm(w http.ResponseWriter, title string, url string, fields [][]string) error {
	return urlFormTemplate.Execute(w, &templateData{Style: template.CSS(styleCSS), Data: map[string]any{
		"Title":  title,
		"URL":    url,
		"Fields": fields,
	}})
}

func generateTextForm(w http.ResponseWriter, title string, url string, fields [][]string, textAreas [][]string) error {
	return textFormTemplate.Execute(w, &templateData{Style: template.CSS(styleCSS), Data: map[string]any{
		"Title":     title,
		"URL":       url,
		"Fields":    fields,
		"TextAreas": textAreas,
	}})
}

func (a *app) shortenHandler(w http.ResponseWriter, r *http.Request) {
	writeShortenedURL := func(w http.ResponseWriter, slug string) {
		short, _ := url.JoinPath(a.config.ShortUrl, slug)
		_, _ = io.WriteString(w, html.EscapeString(short))
	}

	requestURL := r.FormValue("url")
	if requestURL == "" {
		http.Error(w, "url parameter not set", http.StatusBadRequest)
		return
	}

	slug := r.FormValue("slug")
	manualSlug := false
	if slug == "" {
		conn, _ := a.dbpool.Take(r.Context())
		defer a.dbpool.Put(conn)
		_ = sqlitex.Execute(conn, "SELECT slug FROM redirect WHERE url = ?", &sqlitex.ExecOptions{
			Args: []any{requestURL},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				slug = stmt.ColumnText(0)
				return nil
			},
		})
	} else {
		manualSlug = true
	}

	if slug != "" {
		if e, _ := a.slugExists(slug); e {
			if manualSlug {
				http.Error(w, "slug already in use", http.StatusBadRequest)
				return
			}
			writeShortenedURL(w, slug)
			return
		}
	} else {
		exists := true
		var err error
		for exists {
			slug = generateSlug()
			exists, err = a.slugExists(slug)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}

	if err := a.insertRedirect(slug, requestURL, typUrl); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusCreated)
	writeShortenedURL(w, slug)
}

// startHitsAggregator starts a background worker that batches hit increments.
func (a *app) startHitsAggregator() {
	a.hitsWG.Go(func() {
		counts := make(map[string]int)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		flush := func() {
			if len(counts) == 0 {
				return
			}
			// copy and reset
			local := counts
			counts = make(map[string]int)
			// perform updates in a transaction
			a.write.Lock()
			defer a.write.Unlock()
			conn, err := a.dbpool.Take(context.Background())
			if err != nil {
				log.Println("Failed to flush hits:", err.Error())
				return
			}
			defer a.dbpool.Put(conn)
			if err := sqlitex.ExecuteTransient(conn, "BEGIN", nil); err != nil {
				log.Println("Failed to flush hits:", err.Error())
				return
			}
			for slug, cnt := range local {
				if err := sqlitex.Execute(conn, "UPDATE redirect SET hits = hits + ? WHERE slug = ?", &sqlitex.ExecOptions{Args: []any{cnt, slug}}); err != nil {
					log.Println("Failed to flush hits:", err.Error())
					_ = sqlitex.ExecuteTransient(conn, "ROLLBACK", nil)
					return
				}
			}
			if err := sqlitex.ExecuteTransient(conn, "COMMIT", nil); err != nil {
				log.Println("Failed to flush hits:", err.Error())
				_ = sqlitex.ExecuteTransient(conn, "ROLLBACK", nil)
			}
		}
		for {
			select {
			case s, ok := <-a.hitsChan:
				if !ok {
					flush()
					return
				}
				counts[s]++
				// flush if too many accumulated
				if len(counts) > 500 {
					flush()
				}
			case <-ticker.C:
				flush()
			}
		}
	})
}

// stop shuts down the app in order: stop the HTTP server and wait for in-flight
// requests, flush pending hits, then close the database.
func (a *app) stop() {
	a.serverMu.Lock()
	httpServer := a.httpServer
	a.serverMu.Unlock()
	if httpServer != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		if err := httpServer.Shutdown(ctx); err != nil {
			log.Println("Error on server shutdown:", err.Error())
		}
		cancel()
		log.Println("Stopped server")
	}

	// stop aggregator and wait for it and all fallback hit updates to finish
	a.hitsMu.Lock()
	if !a.hitsClosed {
		a.hitsClosed = true
		if a.hitsChan != nil {
			close(a.hitsChan)
		}
	}
	a.hitsMu.Unlock()
	a.hitsWG.Wait()

	_ = a.dbpool.Close()
	log.Println("Closed database")
}

func (a *app) shortenTextHandler(w http.ResponseWriter, r *http.Request) {
	writeShortenedURL := func(w http.ResponseWriter, slug string) {
		short, _ := url.JoinPath(a.config.ShortUrl, slug)
		_, _ = io.WriteString(w, html.EscapeString(short))
	}

	requestText := r.FormValue("text")
	if requestText == "" {
		http.Error(w, "text parameter not set", http.StatusBadRequest)
		return
	}

	slug := r.FormValue("slug")
	manualSlug := false
	if slug == "" {
		conn, _ := a.dbpool.Take(r.Context())
		defer a.dbpool.Put(conn)
		_ = sqlitex.Execute(conn, "SELECT slug FROM redirect WHERE url = ? and type = 'text'", &sqlitex.ExecOptions{
			Args: []any{requestText},
			ResultFunc: func(stmt *sqlite.Stmt) error {
				slug = stmt.ColumnText(0)
				return nil
			},
		})
	} else {
		manualSlug = true
	}

	if slug != "" {
		if e, _ := a.slugExists(slug); e {
			if manualSlug {
				http.Error(w, "slug already in use", http.StatusBadRequest)
				return
			}
			writeShortenedURL(w, slug)
			return
		}
	} else {
		exists := true
		var err error
		for exists {
			slug = generateSlug()
			exists, err = a.slugExists(slug)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
	}

	if err := a.insertRedirect(slug, requestText, typText); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusCreated)
	writeShortenedURL(w, slug)
}

func (a *app) updateHandler(w http.ResponseWriter, r *http.Request) {
	slug := r.FormValue("slug")
	if slug == "" {
		http.Error(w, "Specify the slug to update", http.StatusBadRequest)
		return
	}

	newURL := r.FormValue("new")
	if newURL == "" {
		http.Error(w, "Specify the new URL", http.StatusBadRequest)
		return
	}

	typeString := r.FormValue("type")
	if typeString == "" {
		typeString = "url"
	}

	if e, err := a.slugExists(slug); err != nil || !e {
		http.NotFound(w, r)
		return
	}

	if err := a.updateSlug(r.Context(), newURL, typeString, slug); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, "Slug updated")
}

func (a *app) deleteHandler(w http.ResponseWriter, r *http.Request) {
	slug := r.FormValue("slug")
	if slug == "" {
		http.Error(w, "Specify the slug to delete", http.StatusBadRequest)
		return
	}

	if e, err := a.slugExists(slug); !e || err != nil {
		http.NotFound(w, r)
		return
	}

	if err := a.deleteSlug(slug); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = io.WriteString(w, "Slug deleted")
}

func (a *app) listHandler(w http.ResponseWriter, r *http.Request) {
	type row struct {
		Slug  string
		URL   string
		Type  string
		Hits  int
		Short string
	}
	var list []row

	sort := r.URL.Query().Get("sort")
	dir := r.URL.Query().Get("dir")

	// determine effective direction
	effectiveDir := dir
	if effectiveDir != "asc" && effectiveDir != "desc" {
		// use sensible defaults
		switch sort {
		case "hits":
			effectiveDir = "desc"
		case "slug", "url":
			effectiveDir = "asc"
		default:
			effectiveDir = "desc" // created default
		}
	}

	var orderBy string
	swi := func(s string) string { return strings.ToUpper(s) }
	switch sort {
	case "slug":
		orderBy = "slug COLLATE NOCASE " + swi(effectiveDir)
	case "hits":
		orderBy = "hits " + swi(effectiveDir)
	case "url":
		orderBy = "url COLLATE NOCASE " + swi(effectiveDir)
	default:
		orderBy = "created " + swi(effectiveDir)
	}

	query := "SELECT slug, url, type, hits FROM redirect ORDER BY " + orderBy

	conn, _ := a.dbpool.Take(r.Context())
	err := sqlitex.Execute(conn, query, &sqlitex.ExecOptions{
		ResultFunc: func(stmt *sqlite.Stmt) error {
			var r row
			r.Slug = stmt.ColumnText(0)
			r.URL = stmt.ColumnText(1)
			r.Type = stmt.ColumnText(2)
			r.Hits = stmt.ColumnInt(3)
			if s, _ := url.JoinPath(a.config.ShortUrl, r.Slug); s != "" {
				r.Short = s
			}
			list = append(list, r)
			return nil
		},
	})
	a.dbpool.Put(conn)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	defaultDir := func(col string) string {
		if col == "hits" {
			return "desc"
		}
		return "asc"
	}

	nextDir := func(col string) string {
		if sort == col {
			if dir == "asc" {
				return "desc"
			}
			if dir == "desc" {
				return "asc"
			}
			// dir not set, toggle the default
			if defaultDir(col) == "asc" {
				return "desc"
			}
			return "asc"
		}
		return defaultDir(col)
	}

	indicator := func(col string) string {
		if sort != col {
			return ""
		}
		eff := dir
		if eff != "asc" && eff != "desc" {
			eff = defaultDir(col)
		}
		if eff == "asc" {
			return " ↑"
		}
		return " ↓"
	}

	type pageData struct {
		List          []row
		Sort          string
		Dir           string
		LinkSlug      string
		LinkHits      string
		LinkURL       string
		SlugIndicator string
		HitsIndicator string
		UrlIndicator  string
	}

	pd := &pageData{
		List:          list,
		Sort:          sort,
		Dir:           dir,
		LinkSlug:      nextDir("slug"),
		LinkHits:      nextDir("hits"),
		LinkURL:       nextDir("url"),
		SlugIndicator: indicator("slug"),
		HitsIndicator: indicator("hits"),
		UrlIndicator:  indicator("url"),
	}

	err = listTemplate.Execute(w, &templateData{Style: template.CSS(styleCSS), Data: pd})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}

func (a *app) checkPassword(r *http.Request) bool {
	if a.config.Password == "" {
		return false
	}
	if _, pass, ok := r.BasicAuth(); ok && pass == a.config.Password {
		return true
	}
	return r.FormValue("password") == a.config.Password
}

func (a *app) passwordAttempted(r *http.Request) bool {
	if _, _, ok := r.BasicAuth(); ok {
		return true
	}
	return r.FormValue("password") != ""
}

func generateSlug() string {
	const chars = "0123456789abcdefghijklmnopqrstuvwxyz"
	b := make([]byte, 6)
	for i := range b {
		b[i] = chars[rand.IntN(len(chars))]
	}
	return string(b)
}

func (a *app) shortenedURLHandler(w http.ResponseWriter, r *http.Request) {
	slug := chi.URLParam(r, "slug")

	var redirectURL, typeString string

	conn, _ := a.dbpool.Take(r.Context())
	err := sqlitex.Execute(conn, "SELECT url, type FROM redirect WHERE slug = ? LIMIT 1", &sqlitex.ExecOptions{
		Args: []any{slug},
		ResultFunc: func(stmt *sqlite.Stmt) error {
			redirectURL = stmt.ColumnText(0)
			typeString = stmt.ColumnText(1)
			return nil
		},
	})
	a.dbpool.Put(conn)

	if err != nil || redirectURL == "" || typeString == "" {
		http.NotFound(w, r)
		return
	}

	a.increaseHits(slug)

	switch typeString {
	case typText:
		_, _ = io.WriteString(w, redirectURL)
	default:
		http.Redirect(w, r, redirectURL, http.StatusTemporaryRedirect)
	}
}

func (a *app) defaultURLRedirectHandler(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, a.config.DefaultUrl, http.StatusTemporaryRedirect)
}
