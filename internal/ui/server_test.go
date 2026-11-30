package ui

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prasanthviswanadham/weir/internal/engine"
	"github.com/prasanthviswanadham/weir/pkg/model"
)

func newTestServer(t *testing.T, run func(context.Context) (*Result, error)) (*Server, *httptest.Server) {
	t.Helper()
	s := &Server{Run: run}
	ts := httptest.NewServer(s.Handler(context.Background()))
	t.Cleanup(ts.Close)
	return s, ts
}

type resp struct {
	code int
	hdr  http.Header
	body []byte
}

func call(t *testing.T, method, url string, hdr map[string]string) resp {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return resp{r.StatusCode, r.Header, b}
}

func get(t *testing.T, url string) resp { return call(t, http.MethodGet, url, nil) }

func waitIdle(t *testing.T, s *Server) {
	t.Helper()
	for i := 0; i < 200; i++ {
		s.mu.Lock()
		r := s.running
		s.mu.Unlock()
		if !r {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("analysis did not finish")
}

func TestServerServesSnapshotAndPreview(t *testing.T) {
	f := &model.Finding{ID: "WEIR-abc123", Metric: "m", Action: model.Action{Kind: model.ActionDrop}}
	s, ts := newTestServer(t, func(context.Context) (*Result, error) {
		return &Result{
			Snapshot: &Snapshot{Generated: time.Unix(1, 0), Findings: []*model.Finding{f},
				Files: []engine.FileDiff{{Path: "values.yaml", Diff: "--- a/values.yaml\n+++ b/values.yaml\n"}}},
			Preview: func(_ context.Context, id string) ([]engine.FileDiff, error) {
				if id != f.ID {
					return nil, errors.New("no finding")
				}
				return []engine.FileDiff{{Path: "values.yaml", Diff: "+# " + id}}, nil
			},
		}, nil
	})

	if r := get(t, ts.URL+"/api/snapshot"); r.code != http.StatusNotFound {
		t.Fatalf("snapshot before any run: %d", r.code)
	}
	s.Start()
	waitIdle(t, s)

	var snap Snapshot
	if err := json.Unmarshal(get(t, ts.URL+"/api/snapshot").body, &snap); err != nil || len(snap.Findings) != 1 {
		t.Fatalf("snapshot: %v %+v", err, snap)
	}
	var pv struct{ Files []engine.FileDiff }
	if err := json.Unmarshal(get(t, ts.URL+"/api/preview?id="+f.ID).body, &pv); err != nil || len(pv.Files) != 1 || !strings.Contains(pv.Files[0].Diff, f.ID) {
		t.Fatalf("preview: %v %+v", err, pv)
	}
	if r := get(t, ts.URL+"/api/preview?id=WEIR-nope"); r.code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown preview: %d", r.code)
	}
	if r := get(t, ts.URL+"/api/patch"); r.hdr.Get("Content-Disposition") == "" || !strings.Contains(string(r.body), "+++ b/values.yaml") {
		t.Fatalf("patch should download: %v %s", r.hdr, r.body)
	}
	if r := get(t, ts.URL+"/"); r.hdr.Get("Content-Security-Policy") == "" || !strings.HasPrefix(r.hdr.Get("Content-Type"), "text/html") {
		t.Fatalf("index headers: %v", r.hdr)
	}
}

func TestRefreshNeedsHeaderAndReportsErrors(t *testing.T) {
	s, ts := newTestServer(t, func(context.Context) (*Result, error) { return nil, errors.New("prometheus down") })
	if r := call(t, http.MethodPost, ts.URL+"/api/refresh", nil); r.code != http.StatusForbidden {
		t.Fatalf("refresh without header: %d", r.code)
	}
	if r := call(t, http.MethodPost, ts.URL+"/api/refresh", map[string]string{"X-Weir": "1"}); r.code != http.StatusAccepted {
		t.Fatalf("refresh: %d", r.code)
	}
	waitIdle(t, s)
	var st statusDoc
	_ = json.Unmarshal(get(t, ts.URL+"/api/status").body, &st)
	if st.Error != "prometheus down" || st.Running {
		t.Fatalf("status: %+v", st)
	}
}
