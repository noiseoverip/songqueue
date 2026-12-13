package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed templates static
var assets embed.FS

type Config struct {
	Addr        string
	Users       map[string]string
	Bucket      string
	Prefix      string
	DataDir     string
	MaxUploadMB int64
	// TestMode (MODE=test) skips authentication for local testing: every
	// request is treated as user "test". The server then only listens on
	// localhost, and refuses to start on Cloud Run.
	TestMode bool
}

// testUser is who every request is in MODE=test.
const testUser = "test"

func loadConfig() (*Config, error) {
	c := &Config{
		Addr:        ":" + envOr("PORT", "8080"),
		Bucket:      os.Getenv("GCS_BUCKET"),
		Prefix:      os.Getenv("GCS_PREFIX"),
		DataDir:     envOr("DATA_DIR", "./data"),
		MaxUploadMB: 100,
	}
	if v := os.Getenv("MAX_UPLOAD_MB"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid MAX_UPLOAD_MB %q", v)
		}
		c.MaxUploadMB = n
	}
	switch mode := os.Getenv("MODE"); mode {
	case "":
	case "test":
		if os.Getenv("K_SERVICE") != "" {
			return nil, errors.New("MODE=test is for local testing and is not allowed on Cloud Run")
		}
		c.TestMode = true
		c.Addr = "127.0.0.1" + c.Addr // no authentication: keep it off the network
		return c, nil
	default:
		return nil, fmt.Errorf("invalid MODE %q (only \"test\" is supported)", mode)
	}
	users, err := parseUsers(os.Getenv("AUTH_USERS"))
	if err != nil {
		return nil, err
	}
	c.Users = users
	return c, nil
}

// parseUsers parses "USER:PASSWORD,USER:PASSWORD".
func parseUsers(s string) (map[string]string, error) {
	users := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		u, p, ok := strings.Cut(pair, ":")
		if !ok || u == "" || p == "" {
			return nil, fmt.Errorf("invalid AUTH_USERS entry %q, expected USER:PASSWORD", pair)
		}
		users[u] = p
	}
	if len(users) == 0 {
		return nil, errors.New("AUTH_USERS is required, format USER:PASSWORD,USER:PASSWORD")
	}
	return users, nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// testAuth lets every request in as testUser (MODE=test).
func testAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.SetBasicAuth(testUser, "")
		next.ServeHTTP(w, r)
	})
}

// basicAuth requires valid credentials from cfg.Users for every request.
func basicAuth(users map[string]string, next http.Handler) http.Handler {
	hashed := map[string][32]byte{}
	for u, p := range users {
		hashed[u] = sha256.Sum256([]byte(p))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if ok {
			want, known := hashed[u]
			got := sha256.Sum256([]byte(p))
			if known && subtle.ConstantTimeCompare(want[:], got[:]) == 1 {
				next.ServeHTTP(w, r)
				return
			}
		}
		w.Header().Set("WWW-Authenticate", `Basic realm="SongQueue", charset="UTF-8"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	})
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	ctx := context.Background()

	var store Storage
	if cfg.Bucket != "" {
		store, err = newGCSStorage(ctx, cfg.Bucket, cfg.Prefix)
		log.Printf("storage: gs://%s/%s", cfg.Bucket, cfg.Prefix)
	} else {
		store, err = newLocalStorage(cfg.DataDir)
		log.Printf("storage: GCS_BUCKET not set, using local directory %s (development only)", cfg.DataDir)
	}
	if err != nil {
		log.Fatal(err)
	}

	staticFS, _ := fs.Sub(assets, "static")
	app, err := newApp(NewRepo(store), cfg.MaxUploadMB<<20)
	if err != nil {
		log.Fatal(err)
	}

	mux := http.NewServeMux()
	app.routes(mux)
	mux.Handle("GET /static/", http.StripPrefix("/static/", staticHandler(http.FileServerFS(staticFS))))

	var handler http.Handler
	if cfg.TestMode {
		log.Printf("MODE=test: authentication is OFF, every request is user %q", testUser)
		handler = testAuth(mux)
	} else {
		handler = basicAuth(cfg.Users, mux)
	}

	srv := &http.Server{
		Addr:              cfg.Addr,
		Handler:           logRequests(handler),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		log.Printf("listening on %s", cfg.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
	shutdownCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

// assetVersion changes whenever the embedded static files change, so asset
// URLs can be cached for a long time.
var assetVersion = func() string {
	h := sha256.New()
	_ = fs.WalkDir(assets, "static", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := assets.ReadFile(p)
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:12]
}()

func staticHandler(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == assetVersion {
			w.Header().Set("Cache-Control", "private, max-age=604800, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		h.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(s int) { w.status = s; w.ResponseWriter.WriteHeader(s) }

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: 200}
		next.ServeHTTP(sw, r)
		log.Printf("%s %s %d %s", r.Method, r.URL.Path, sw.status, time.Since(start).Round(time.Millisecond))
	})
}
