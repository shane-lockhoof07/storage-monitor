package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"storage-monitor/internal/demo"
	"storage-monitor/internal/release"
	"storage-monitor/internal/status"
)

//go:embed templates/*.html static/*
var assets embed.FS

// Source gives the snapshot to show for a request. Live mode ignores the
// request; demo mode reads ?scenario= from it.
type Source func(r *http.Request) *status.Snapshot

// StoreSource serves the latest document the collector sent.
func StoreSource(st *status.Store) Source {
	return func(*http.Request) *status.Snapshot { return st.Get() }
}

// DemoSource serves made-up data, picked by ?scenario=.
func DemoSource() Source {
	return func(r *http.Request) *status.Snapshot {
		return demo.Snapshot(r.URL.Query().Get("scenario"), time.Now())
	}
}

// Server serves the dashboard. Ingest is a separate handler (IngestHandler) on
// its own port, so the ingress that fronts this one can never reach it.
type Server struct {
	source Source
	tmpl   *template.Template
	log    *slog.Logger
	demo   bool
	// prefix is the base path the app is served under, normalised to either ""
	// or a leading-slash path with no trailing slash (e.g. "/storage").
	prefix string
	// assets is a hash of the static files, part of their URLs.
	assets string
	// Release gives the version and whether there is a newer one.
	Release func() release.Notice
}

// NewServer parses templates at construction so a malformed template fails at
// startup rather than on a request.
func NewServer(src Source, logger *slog.Logger, prefix string, demoMode bool) (*Server, error) {
	tmpl, err := template.New("").Funcs(template.FuncMap{
		// Percentages feed inline width styles; clamp so a bad value cannot
		// blow out the layout.
		"clamp": func(v float64) float64 {
			if v < 0 {
				return 0
			}
			if v > 100 {
				return 100
			}
			return v
		},
	}).ParseFS(assets, "templates/*.html")
	if err != nil {
		return nil, err
	}
	version, err := assetVersion()
	if err != nil {
		return nil, err
	}
	return &Server{source: src, tmpl: tmpl, log: logger, demo: demoMode, prefix: normalizePrefix(prefix), assets: version}, nil
}

// assetVersion hashes the static files, so their URLs change when they do.
func assetVersion() (string, error) {
	h := sha256.New()
	err := fs.WalkDir(assets, "static", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := assets.ReadFile(path)
		h.Write([]byte(path))
		h.Write(b)
		return err
	})
	return hex.EncodeToString(h.Sum(nil))[:12], err
}

// normalizePrefix turns user input ("storage", "/storage/", "") into either ""
// or "/storage", so callers can concatenate it without double slashes.
func normalizePrefix(p string) string {
	p = strings.Trim(strings.TrimSpace(p), "/")
	if p == "" {
		return ""
	}
	return "/" + p
}

// Routes builds the public HTTP handler.
//
// When the app is served under a path prefix (behind the shared ingress at
// /storage, say), every route is registered under that prefix too, and the
// template's asset URLs carry it. /healthz also stays at the root for the
// kubelet's probes, which bypass the ingress.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	p := s.prefix

	mux.Handle("GET "+p+"/static/", http.StripPrefix(p, s.cacheAssets(http.FileServer(http.FS(assets)))))
	mux.HandleFunc("GET "+p+"/{$}", s.handleDashboard)
	mux.HandleFunc("GET "+p+"/api/status", s.handleAPIStatus)
	mux.HandleFunc("GET "+p+"/healthz", handleHealthz)
	if p != "" {
		mux.HandleFunc("GET /healthz", handleHealthz)
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, p+"/", http.StatusFound)
		})
	}
	return s.withLogging(withSecurityHeaders(mux))
}

// cacheAssets lets browsers keep a static file for good if the URL names the
// version this build has. An open page reloads every minute, and need not fetch
// these again. Any other version (two builds during a rollout) is not kept.
func (s *Server) cacheAssets(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("v") == s.assets {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	page := BuildPage(s.source(r))
	page.Prefix = s.prefix
	page.Assets = s.assets
	if s.Release != nil {
		page.Release = s.Release()
	}
	if s.demo {
		page.Demo = true
		page.Scenarios = demo.Scenarios
		page.Scenario = r.URL.Query().Get("scenario")
		if !demo.Valid(page.Scenario) {
			page.Scenario = "healthy"
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "dashboard.html", page); err != nil {
		// Headers are likely already sent, so this cannot become a 500; log it.
		s.log.Error("template", "err", err)
	}
}

// handleAPIStatus exposes the collector document plus freshness metadata.
func (s *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	snap := s.source(r)
	if snap.LoadError != "" {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": snap.LoadError})
		return
	}
	out := map[string]any{
		"status":          snap.Doc,
		"age_seconds":     int(snap.Age.Seconds()),
		"stale":           snap.Stale,
		"schema_mismatch": snap.SchemaMismatch,
	}
	if s.Release != nil {
		out["release"] = s.Release()
	}
	writeJSON(w, http.StatusOK, out)
}

// handleHealthz reports only that the server is answering.
//
// It must not depend on having data: readiness gates the Service, and the
// collector reaches the pod through that Service, so a "no data, not ready"
// rule would keep the first report from ever arriving. Storage health is
// something to display, never a reason to restart the pod.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// IngestHandler accepts the collector's document: POST /api/ingest with a
// bearer token. It is served on a separate port that the Service exposes only
// inside the cluster, and a NetworkPolicy admits only the node.
func IngestHandler(st *status.Store, token string, log *slog.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/ingest", func(w http.ResponseWriter, r *http.Request) {
		got, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
			log.Warn("ingest rejected: bad token", "remote", r.RemoteAddr)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if ct := r.Header.Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "send application/json"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, status.MaxBytes)
		doc, err := status.Decode(r.Body)
		if err != nil {
			var tooBig *http.MaxBytesError
			if errors.As(err, &tooBig) {
				writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "too large"})
				return
			}
			log.Warn("ingest rejected: invalid document", "err", err)
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid document"})
			return
		}
		if st.Get().Doc == nil {
			log.Info("first report from the host collector", "host", doc.Hostname)
		}
		st.Put(doc)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
	})
	return withSecurityHeaders(mux)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// No external resources are used. 'unsafe-inline' styles remain for
		// the bar widths, which are clamped numbers.
		h.Set("Content-Security-Policy",
			"default-src 'none'; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		// Always revalidate: a cached page showing a healthy array after one
		// has failed is exactly what this app exists to prevent. Only static
		// files are kept; see cacheAssets.
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	code int
}

func (r *statusRecorder) WriteHeader(c int) {
	r.code = c
	r.ResponseWriter.WriteHeader(c)
}

// withLogging writes one line per request, skipping health probes.
func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/healthz") {
			next.ServeHTTP(w, r)
			return
		}
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "code", rec.code,
			"ms", time.Since(start).Milliseconds())
	})
}
