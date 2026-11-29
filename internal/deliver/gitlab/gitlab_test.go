package gitlab

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
)

func TestUpsertMR(t *testing.T) {
	var commits []map[string]any
	var created map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.EscapedPath()
		const base = "/api/v4/projects/grp%2Fcfg"
		switch {
		case r.Header.Get("PRIVATE-TOKEN") != "t":
			w.WriteHeader(401)
		case strings.HasPrefix(path, base+"/repository/files/"):
			if strings.Contains(path, "existing.yaml") {
				_, _ = w.Write([]byte("old"))
				return
			}
			w.WriteHeader(404)
		case path == base+"/merge_requests" && r.Method == "GET":
			_, _ = w.Write([]byte("[]"))
		case path == base+"/merge_requests":
			_ = json.NewDecoder(r.Body).Decode(&created)
			_, _ = w.Write([]byte(`{"iid": 7, "web_url": "https://gl/mr/7", "state": "opened"}`))
		case path == base+"/repository/commits":
			var c map[string]any
			_ = json.NewDecoder(r.Body).Decode(&c)
			commits = append(commits, c)
			_, _ = w.Write([]byte(`{"id":"abc"}`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("GL", "t")
	p, err := New(srv.URL+"/api/v4", "grp/cfg", "main", secret.GitAuth{TokenEnv: "GL"}, srv.Client())
	if err != nil {
		t.Fatal(err)
	}
	pr, isNew, err := p.UpsertPR(context.Background(), deliver.PRSpec{Branch: "weir/proposal", Title: "t", Body: "b",
		Files: []emit.File{{Path: "weir/new.yaml", Content: []byte("x")}, {Path: "existing.yaml", Content: []byte("y")}}, Message: "m"})
	if err != nil {
		t.Fatal(err)
	}
	if !isNew || pr.Number != 7 || pr.State != "open" {
		t.Fatalf("mr: %+v", pr)
	}
	if len(commits) != 1 || commits[0]["force"] != true || commits[0]["start_branch"] != "main" {
		t.Fatalf("commit: %+v", commits)
	}
	acts := commits[0]["actions"].([]any)
	if acts[0].(map[string]any)["action"] != "create" || acts[1].(map[string]any)["action"] != "update" {
		t.Fatalf("actions: %+v", acts)
	}
	if created["source_branch"] != "weir/proposal" || created["target_branch"] != "main" {
		t.Fatalf("mr create: %+v", created)
	}
}
