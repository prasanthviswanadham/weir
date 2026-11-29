package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/prasanthviswanadham/weir/internal/deliver/github"
	"github.com/prasanthviswanadham/weir/internal/secret"
	"github.com/prasanthviswanadham/weir/internal/testutil/fakegithub"
)

func TestProposeVerifyRevertGitHub(t *testing.T) {
	gh := fakegithub.New("acme", "obs-config", "tok123", map[string]string{"README.md": "config repo\n"})
	defer gh.Close()
	t.Setenv("GIT_TOKEN", "tok123")

	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 100 }\n")
	e.Cfg.Mode = "propose"
	e.Cfg.Output.Repo.Provider = "github"
	e.Cfg.Output.Repo.Name = "acme/obs-config"
	e.Cfg.Output.Repo.Labels = []string{"weir"}
	p, err := github.New(gh.URL, "acme/obs-config", "main", secret.GitAuth{TokenEnv: "GIT_TOKEN"}, gh.Client())
	if err != nil {
		t.Fatal(err)
	}
	e.Repo = p
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)

	col, err := e.Collect(ctx, st, Both)
	if err != nil {
		t.Fatal(err)
	}
	plan := e.Analyze(col, st)
	res, err := e.Propose(ctx, st, plan)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Created || res.PR.Number != 1 {
		t.Fatalf("propose: %+v", res)
	}
	content, ok := gh.File("weir/proposal", "weir/otelcol-processors.yaml")
	if !ok || !strings.Contains(content, "grpc.debug.latency") {
		t.Fatalf("branch file missing or wrong: %v\n%s", ok, content)
	}
	if _, ok := gh.File("weir/proposal", "README.md"); !ok {
		t.Fatal("branch must be based on main")
	}
	if pr := gh.PRs[0]; !strings.Contains(pr.Body, "Weir: save") || !strings.Contains(pr.Body, findingsMarker) || len(pr.Labels) != 1 {
		t.Fatalf("PR body/labels: %+v", pr)
	}

	// Second run updates the same PR instead of opening another (FR-41).
	res, err = e.Propose(ctx, st, e.Analyze(col, st))
	if err != nil {
		t.Fatal(err)
	}
	if res.Created || len(gh.PRs) != 1 {
		t.Fatalf("second propose should update: %+v, prs=%d", res, len(gh.PRs))
	}

	// Merge, then verify against a backend where the dropped family is gone.
	gh.Merge(1)
	if err := e.SyncPRs(ctx, st); err != nil {
		t.Fatal(err)
	}
	if st.PR(1).MergedAt == nil {
		t.Fatal("merge not recorded")
	}
	e.Cfg.Verify.Settle = 0
	for i, it := range col.Items {
		if it.Name == "grpc_debug_latency_seconds" {
			col.Items[i].Series = 0
		}
	}
	vs, err := e.Verify(ctx, st, col, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 1 || !vs[0].Posted || vs[0].MeasuredSeries != 36 {
		t.Fatalf("verify: %+v", vs)
	}
	if c := gh.PRs[0].Comments; len(c) != 1 || !strings.Contains(c[0], "measured after merge") {
		t.Fatalf("verify comment: %v", c)
	}

	// Revert opens a revert PR and snoozes the findings.
	rev, err := e.Revert(ctx, st, 1)
	if err != nil {
		t.Fatal(err)
	}
	if rev.Number != 2 || len(gh.Reverts) != 1 || len(st.Snoozed) == 0 {
		t.Fatalf("revert: %+v reverts=%v snoozed=%v", rev, gh.Reverts, st.Snoozed)
	}
	// Snoozed findings are not proposed again.
	again := e.Analyze(col, st)
	for _, f := range again.Proposed() {
		if _, ok := st.Snoozed[f.ID]; ok {
			t.Fatalf("snoozed finding re-proposed: %s", f.ID)
		}
	}
}

func TestClosedPRSnoozes(t *testing.T) {
	gh := fakegithub.New("acme", "cfg", "tok", map[string]string{"a": "b"})
	defer gh.Close()
	t.Setenv("GIT_TOKEN", "tok")
	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 100 }\n")
	e.Cfg.Output.Repo.Name = "acme/cfg"
	p, _ := github.New(gh.URL, "acme/cfg", "main", secret.GitAuth{TokenEnv: "GIT_TOKEN"}, gh.Client())
	e.Repo = p
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, _ := e.Collect(ctx, st, Both)
	if _, err := e.Propose(ctx, st, e.Analyze(col, st)); err != nil {
		t.Fatal(err)
	}
	gh.ClosePR(1)
	if err := e.SyncPRs(ctx, st); err != nil {
		t.Fatal(err)
	}
	if st.PR(1).ClosedAt == nil || len(st.Snoozed) != len(st.PR(1).Findings) {
		t.Fatalf("closed PR should snooze its findings: %+v %v", st.PR(1), st.Snoozed)
	}
	if n := len(e.Analyze(col, st).Proposed()); n != 0 {
		t.Fatalf("expected nothing proposed after close, got %d", n)
	}
}

func TestCheckRatchet(t *testing.T) {
	e, _ := setup(t, "limits: { maxSeriesPercentPerPR: 100 }\n")
	ctx := context.Background()
	st, _ := e.Store.Load(ctx)
	col, _ := e.Collect(ctx, st, Both)
	p := e.Analyze(col, st)
	r := e.Check(st, p, 5, 0, false)
	if !r.FirstRun || st.Baseline == nil {
		t.Fatalf("first run should record baseline: %+v", r)
	}
	r = e.Check(st, p, 5, 0, false)
	if r.Over || len(r.NewFindings) != 0 {
		t.Fatalf("same waste should pass: %+v", r)
	}
	st.Baseline.FindingIDs = nil // pretend everything is new
	r = e.Check(st, p, 1, 0, false)
	if !r.Over {
		t.Fatalf("new waste over a 1%% budget should fail: %+v", r)
	}
}
