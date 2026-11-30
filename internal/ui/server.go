// Package ui serves a local web page for one Weir config: the usage
// picture, every finding with its evidence, the change each finding needs
// in the config repo, and what blocks the rest. It is read-only: it never
// writes files or opens pull requests.
package ui

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/internal/guard"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

//go:embed index.html
var indexHTML []byte

// Snapshot is one analysis as the page shows it. Like every report, it
// holds no label values.
type Snapshot struct {
	Generated   time.Time        `json:"generated"`
	Version     string           `json:"weirVersion"`
	Mode        string           `json:"mode"`
	Currency    string           `json:"currency"`
	Window      string           `json:"window"`
	MinAge      string           `json:"minAge"`
	MaxPercent  float64          `json:"maxSeriesPercentPerPR"`
	Incomplete  bool             `json:"incomplete"`
	Emitters    []string         `json:"emitters"`
	Totals      guard.Totals     `json:"totals"`
	TotalSeries int64            `json:"totalSeries"`
	Coverage    model.Coverage   `json:"coverage"`
	Notices     []string         `json:"notices,omitempty"`
	Warnings    []string         `json:"warnings,omitempty"`
	Findings    []*model.Finding `json:"findings"`
	// Labels are each metric's labels, highest cardinality first.
	Labels map[string][]model.LabelInfo `json:"labels"`
	// Files are the changes this run proposes, per file.
	Files []engine.FileDiff `json:"files"`
	// RenderError is set when the findings could not be rendered.
	RenderError string `json:"renderError,omitempty"`
}

// Result is one run: the snapshot, and a way to preview a single finding
// against the same plan.
type Result struct {
	Snapshot *Snapshot
	Preview  func(ctx context.Context, id string) ([]engine.FileDiff, error)
}

// Server runs the analysis on demand and serves the page.
type Server struct {
	// Run collects, analyses and renders once.
	Run    func(ctx context.Context) (*Result, error)
	Logger *slog.Logger

	ctx       context.Context
	mu        sync.Mutex
	running   bool
	started   time.Time
	lastErr   string
	last      *Result
	previewMu sync.Mutex
}

// LabelsOf lists an item's labels, highest cardinality first.
func LabelsOf(it *model.Item) []model.LabelInfo {
	out := make([]model.LabelInfo, 0, len(it.Labels))
	for _, l := range it.Labels {
		if l != nil {
			out = append(out, *l)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Cardinality != out[j].Cardinality {
			return out[i].Cardinality > out[j].Cardinality
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Handler returns the HTTP handler. ctx bounds every analysis it starts.
func (s *Server) Handler(ctx context.Context) http.Handler {
	s.ctx = ctx
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /api/status", s.status)
	mux.HandleFunc("GET /api/snapshot", s.snapshot)
	mux.HandleFunc("POST /api/refresh", s.refresh)
	mux.HandleFunc("GET /api/preview", s.preview)
	mux.HandleFunc("GET /api/patch", s.patch)
	return securityHeaders(mux)
}

// Start begins an analysis unless one is running.
func (s *Server) Start() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.running {
		return false
	}
	s.running, s.started, s.lastErr = true, time.Now(), ""
	go func() {
		res, err := s.Run(s.ctx)
		s.mu.Lock()
		defer s.mu.Unlock()
		s.running = false
		if err != nil {
			s.lastErr = err.Error()
			if s.Logger != nil {
				s.Logger.Error("analysis failed", "err", err)
			}
			return
		}
		s.last = res
	}()
	return true
}

func securityHeaders(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline'; style-src 'unsafe-inline'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		h.ServeHTTP(w, r)
	})
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(indexHTML)
}

type statusDoc struct {
	Running   bool       `json:"running"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	Error     string     `json:"error,omitempty"`
	Generated *time.Time `json:"generated,omitempty"`
}

func (s *Server) status(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	d := statusDoc{Running: s.running, Error: s.lastErr}
	if s.running {
		t := s.started
		d.StartedAt = &t
	}
	if s.last != nil {
		t := s.last.Snapshot.Generated
		d.Generated = &t
	}
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, d)
}

func (s *Server) current() *Result {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.last
}

func (s *Server) snapshot(w http.ResponseWriter, _ *http.Request) {
	res := s.current()
	if res == nil {
		writeError(w, http.StatusNotFound, errors.New("no analysis yet"))
		return
	}
	writeJSON(w, http.StatusOK, res.Snapshot)
}

// refresh requires a custom header, which a page on another site cannot
// send without a CORS preflight this server never answers.
func (s *Server) refresh(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Weir") != "1" {
		writeError(w, http.StatusForbidden, errors.New("missing X-Weir header"))
		return
	}
	started := s.Start()
	writeJSON(w, http.StatusAccepted, map[string]bool{"started": started})
}

func (s *Server) preview(w http.ResponseWriter, r *http.Request) {
	res := s.current()
	if res == nil {
		writeError(w, http.StatusNotFound, errors.New("no analysis yet"))
		return
	}
	id := r.URL.Query().Get("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, errors.New("id is required"))
		return
	}
	// Emitters cache state; render one preview at a time.
	s.previewMu.Lock()
	ds, err := res.Preview(r.Context(), id)
	s.previewMu.Unlock()
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": ds})
}

func (s *Server) patch(w http.ResponseWriter, _ *http.Request) {
	res := s.current()
	if res == nil {
		writeError(w, http.StatusNotFound, errors.New("no analysis yet"))
		return
	}
	w.Header().Set("Content-Type", "text/x-diff; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="weir.patch"`)
	for _, f := range res.Snapshot.Files {
		_, _ = w.Write([]byte(f.Diff))
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}
