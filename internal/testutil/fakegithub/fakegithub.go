// Package fakegithub is an in-memory stand-in for the parts of the GitHub
// REST and GraphQL APIs that Weir uses. Tests only.
package fakegithub

import (
	"crypto/sha1" // #nosec G505 -- fake object ids, not security
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// PR is a fake pull request.
type PR struct {
	Number   int
	Head     string
	Base     string
	Title    string
	Body     string
	State    string // open | closed
	MergedAt *time.Time
	Labels   []string
	Comments []string
}

// Server is the fake.
type Server struct {
	*httptest.Server
	mu      sync.Mutex
	Owner   string
	Repo    string
	Token   string
	refs    map[string]string            // branch -> commit
	commits map[string][2]string         // commit -> {tree, parent}
	trees   map[string]map[string]string // tree -> path -> content
	PRs     []*PR
	Reverts []int
}

// New starts a fake with branch main holding files.
func New(owner, repo, token string, files map[string]string) *Server {
	s := &Server{Owner: owner, Repo: repo, Token: token, refs: map[string]string{}, commits: map[string][2]string{}, trees: map[string]map[string]string{}}
	tree := s.putTree(copyMap(files))
	s.refs["main"] = s.putCommit(tree, "")
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

func copyMap(m map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func id(parts ...string) string {
	h := sha1.New() // #nosec G401
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s *Server) putTree(files map[string]string) string {
	keys := make([]string, 0, len(files))
	for k := range files {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		parts = append(parts, k, files[k])
	}
	t := id(parts...)
	s.trees[t] = files
	return t
}

func (s *Server) putCommit(tree, parent string) string {
	c := id(tree, parent, fmt.Sprint(len(s.commits)))
	s.commits[c] = [2]string{tree, parent}
	return c
}

// File returns a file on a branch.
func (s *Server) File(branch, path string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.refs[branch]
	if !ok {
		return "", false
	}
	v, ok := s.trees[s.commits[c][0]][path]
	return v, ok
}

// Merge merges a PR into its base (fast-forward to the head tree).
func (s *Server) Merge(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.PRs {
		if p.Number == n {
			now := time.Now().UTC()
			p.MergedAt, p.State = &now, "closed"
			s.refs[p.Base] = s.refs[p.Head]
		}
	}
}

// ClosePR closes a PR without merging.
func (s *Server) ClosePR(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range s.PRs {
		if p.Number == n {
			p.State = "closed"
		}
	}
}

func (s *Server) pr(n int) *PR {
	for _, p := range s.PRs {
		if p.Number == n {
			return p
		}
	}
	return nil
}

func (s *Server) prJSON(p *PR) map[string]any {
	m := map[string]any{
		"number": p.Number, "html_url": fmt.Sprintf("https://github.example/%s/%s/pull/%d", s.Owner, s.Repo, p.Number),
		"state": p.State, "body": p.Body, "node_id": fmt.Sprintf("PR_%d", p.Number), "head": map[string]string{"ref": p.Head},
		"merge_commit_sha": "",
	}
	if p.MergedAt != nil {
		m["merged_at"] = p.MergedAt.Format(time.RFC3339)
		m["merge_commit_sha"] = s.refs[p.Base]
	}
	return m
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+s.Token {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
		return
	}
	reply := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	var in map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
	}
	if r.URL.Path == "/graphql" {
		vars, _ := in["variables"].(map[string]any)
		n, _ := strconv.Atoi(strings.TrimPrefix(fmt.Sprint(vars["id"]), "PR_"))
		orig := s.pr(n)
		if orig == nil || orig.MergedAt == nil {
			reply(200, map[string]any{"errors": []any{map[string]string{"message": "not merged"}}})
			return
		}
		s.Reverts = append(s.Reverts, n)
		np := &PR{Number: len(s.PRs) + 1, Head: fmt.Sprintf("revert-%d", n), Base: orig.Base, Title: fmt.Sprint(vars["title"]), State: "open"}
		s.PRs = append(s.PRs, np)
		reply(200, map[string]any{"data": map[string]any{"revertPullRequest": map[string]any{"revertPullRequest": map[string]any{"number": np.Number, "url": "https://github.example/pull/" + fmt.Sprint(np.Number)}}}})
		return
	}
	prefix := fmt.Sprintf("/repos/%s/%s", s.Owner, s.Repo)
	path := strings.TrimPrefix(r.URL.Path, prefix)
	switch {
	case r.Method == "GET" && strings.HasPrefix(path, "/git/ref/heads/"):
		b := strings.TrimPrefix(path, "/git/ref/heads/")
		c, ok := s.refs[b]
		if !ok {
			reply(404, map[string]string{"message": "Not Found"})
			return
		}
		reply(200, map[string]any{"object": map[string]string{"sha": c}})
	case r.Method == "GET" && strings.HasPrefix(path, "/git/commits/"):
		c := s.commits[strings.TrimPrefix(path, "/git/commits/")]
		reply(200, map[string]any{"tree": map[string]string{"sha": c[0]}})
	case r.Method == "POST" && path == "/git/trees":
		files := map[string]string{}
		if bt, ok := in["base_tree"].(string); ok {
			files = copyMap(s.trees[bt])
		}
		for _, e := range in["tree"].([]any) {
			em := e.(map[string]any)
			files[em["path"].(string)] = em["content"].(string)
		}
		reply(201, map[string]string{"sha": s.putTree(files)})
	case r.Method == "POST" && path == "/git/commits":
		parent := ""
		if ps, ok := in["parents"].([]any); ok && len(ps) > 0 {
			parent = ps[0].(string)
		}
		reply(201, map[string]string{"sha": s.putCommit(in["tree"].(string), parent)})
	case r.Method == "PATCH" && strings.HasPrefix(path, "/git/refs/heads/"):
		b := strings.TrimPrefix(path, "/git/refs/heads/")
		if _, ok := s.refs[b]; !ok {
			reply(422, map[string]string{"message": "Reference does not exist"})
			return
		}
		s.refs[b] = in["sha"].(string)
		reply(200, map[string]any{})
	case r.Method == "POST" && path == "/git/refs":
		s.refs[strings.TrimPrefix(in["ref"].(string), "refs/heads/")] = in["sha"].(string)
		reply(201, map[string]any{})
	case r.Method == "GET" && strings.HasPrefix(path, "/contents/"):
		ref := r.URL.Query().Get("ref")
		c, ok := s.refs[ref]
		v, ok2 := s.trees[s.commits[c][0]][strings.TrimPrefix(path, "/contents/")]
		if !ok || !ok2 {
			reply(404, map[string]string{"message": "Not Found"})
			return
		}
		_, _ = w.Write([]byte(v))
	case r.Method == "GET" && path == "/pulls":
		head := strings.TrimPrefix(r.URL.Query().Get("head"), s.Owner+":")
		state := r.URL.Query().Get("state")
		var out []any
		for i := len(s.PRs) - 1; i >= 0; i-- {
			p := s.PRs[i]
			if p.Head == head && (state == "" || p.State == state) {
				out = append(out, s.prJSON(p))
			}
		}
		reply(200, out)
	case r.Method == "POST" && path == "/pulls":
		p := &PR{Number: len(s.PRs) + 1, Head: in["head"].(string), Base: in["base"].(string), Title: in["title"].(string), Body: in["body"].(string), State: "open"}
		s.PRs = append(s.PRs, p)
		reply(201, s.prJSON(p))
	case strings.HasPrefix(path, "/pulls/"):
		n, _ := strconv.Atoi(strings.TrimPrefix(path, "/pulls/"))
		p := s.pr(n)
		if p == nil {
			reply(404, map[string]string{"message": "Not Found"})
			return
		}
		if r.Method == "PATCH" {
			p.Title, p.Body = in["title"].(string), in["body"].(string)
		}
		reply(200, s.prJSON(p))
	case r.Method == "POST" && strings.HasPrefix(path, "/issues/"):
		parts := strings.Split(path, "/")
		n, _ := strconv.Atoi(parts[2])
		p := s.pr(n)
		if p == nil {
			reply(404, map[string]string{"message": "Not Found"})
			return
		}
		switch parts[3] {
		case "comments":
			p.Comments = append(p.Comments, in["body"].(string))
		case "labels":
			for _, l := range in["labels"].([]any) {
				p.Labels = append(p.Labels, l.(string))
			}
		}
		reply(201, map[string]any{})
	default:
		reply(404, map[string]string{"message": "fake: unhandled " + r.Method + " " + r.URL.Path})
	}
}
