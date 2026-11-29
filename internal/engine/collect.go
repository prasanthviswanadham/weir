// Package engine runs Weir's pipeline: collect → analyze → recommend →
// guard → emit → deliver. Commands call into it.
package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/naming"
	"github.com/prasanthviswanadham/weir/internal/promql"
	"github.com/prasanthviswanadham/weir/internal/source/common"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/emit"
	"github.com/prasanthviswanadham/weir/pkg/model"
	"github.com/prasanthviswanadham/weir/pkg/source"
	"github.com/prasanthviswanadham/weir/pkg/state"

	_ "github.com/prasanthviswanadham/weir/internal/source/all" // register sources
)

// Engine holds dependencies for one run.
type Engine struct {
	Cfg    *config.Config
	Store  state.Store
	Logger *slog.Logger
	Now    func() time.Time
	HTTP   *http.Client
	// Repo is the Git provider for the output repo, when configured.
	Repo deliver.Provider

	emitters map[string]emit.Emitter
}

// New returns an engine with defaults.
func New(cfg *config.Config, store state.Store, logger *slog.Logger) *Engine {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}
	return &Engine{Cfg: cfg, Store: store, Logger: logger, Now: time.Now}
}

// Phases selects which sources to run.
type Phases struct {
	Snapshot    bool
	Incremental bool
}

// Both runs every source.
var Both = Phases{Snapshot: true, Incremental: true}

// Collected is the merged output of every source.
type Collected struct {
	Now        time.Time
	Items      []*model.Item
	References []model.Reference
	Coverage   model.Coverage
	Collector  *model.CollectorTopology
	Warnings   []string
	// TotalUsers is the number of distinct users in the window (FR-12).
	TotalUsers int
	// UsersKnown is false when no source provides user identity.
	UsersKnown bool
	// QueryEvents is the number of new ad-hoc executions read this run.
	QueryEvents int
}

// ReadRepoFile reads a file from the output repo: a provider when
// configured, otherwise output.repo.local.
func (e *Engine) ReadRepoFile(ctx context.Context, path string) ([]byte, bool, error) {
	if e.Repo != nil {
		return e.Repo.ReadFile(ctx, "", path)
	}
	if local := e.Cfg.Output.Repo.Local; local != "" {
		p := filepath.Join(e.Cfg.Resolve(local), path)
		data, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return data, err == nil, err
	}
	return nil, false, nil
}

func (e *Engine) env() source.Env {
	env := source.Env{BaseDir: e.Cfg.BaseDir, HTTP: e.HTTP, Logger: e.Logger}
	if e.Repo != nil || e.Cfg.Output.Repo.Local != "" {
		env.ReadRepoFile = e.ReadRepoFile
	}
	return env
}

// Collect runs the selected sources, updates st (query usage, first seen,
// cursors) and returns the merged inventory and references.
func (e *Engine) Collect(ctx context.Context, st *state.State, ph Phases) (*Collected, error) {
	now := e.Now().UTC()
	window := e.Cfg.Window.D()
	out := &Collected{Now: now, Coverage: model.Coverage{Kinds: map[model.SourceKind]int{}}}

	type result struct {
		spec  source.Spec
		src   source.Source
		batch *source.Batch
		err   error
	}
	var srcs []result
	for _, spec := range e.Cfg.Sources {
		s, err := source.New(spec, e.env())
		if err != nil {
			return nil, &config.Error{Err: err}
		}
		if (s.Phase() == source.PhaseSnapshot && !ph.Snapshot) || (s.Phase() == source.PhaseIncremental && !ph.Incremental) {
			continue
		}
		srcs = append(srcs, result{spec: spec, src: s})
	}

	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i := range srcs {
		wg.Add(1)
		go func(r *result) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			req := source.Request{Now: now, Window: window, MinAge: e.Cfg.MinAge.D()}
			if r.src.Phase() == source.PhaseIncremental {
				req.Since = st.Cursors[r.src.Name()]
				if min := now.Add(-window); req.Since.Before(min) {
					req.Since = min
				}
			}
			start := time.Now()
			r.batch, r.err = r.src.Collect(ctx, req)
			e.Logger.Debug("source collected", "source", r.src.Name(), "type", r.src.Type(), "duration", time.Since(start), "error", r.err)
		}(&srcs[i])
	}
	wg.Wait()

	itemsByName := map[string]*model.Item{}
	var snapshotRefs []model.Reference
	for _, r := range srcs {
		status := model.SourceStatus{Name: r.src.Name(), Type: r.src.Type(), Required: r.spec.Required, OK: r.err == nil}
		if r.err != nil {
			status.Error = r.err.Error()
			out.Warnings = append(out.Warnings, fmt.Sprintf("source %s failed: %v", r.src.Name(), r.err))
			e.Logger.Warn("source failed", "source", r.src.Name(), "required", r.spec.Required, "error", r.err)
		}
		out.Coverage.Sources = append(out.Coverage.Sources, status)
		if r.batch == nil {
			continue
		}
		b := r.batch
		out.Warnings = append(out.Warnings, b.Warnings...)
		for k, n := range b.Coverage {
			out.Coverage.Add(k, n)
		}
		for i := range b.Items {
			mergeItem(itemsByName, &b.Items[i])
		}
		snapshotRefs = append(snapshotRefs, b.References...)
		if b.Collector != nil {
			if out.Collector == nil {
				out.Collector = &model.CollectorTopology{}
			}
			out.Collector.Configs = append(out.Collector.Configs, b.Collector.Configs...)
		}
		if len(b.QueryEvents) > 0 || r.src.Phase() == source.PhaseIncremental {
			cursor := st.Cursors[r.src.Name()]
			for _, ev := range b.QueryEvents {
				q := normalizeQuery(ev.Query)
				st.RecordQuery(Fingerprint(q), q, ev.Time, ev.UserHash)
				if ev.Time.After(cursor) {
					cursor = ev.Time
				}
			}
			out.QueryEvents += len(b.QueryEvents)
			if r.err == nil {
				st.Cursors[r.src.Name()] = cursor
			}
		}
	}

	// Rolling window (FR-7).
	st.Prune(now, window)

	for _, it := range itemsByName {
		if fs, ok := st.FirstSeen[it.Name]; ok {
			it.FirstSeen = fs
		} else {
			st.FirstSeen[it.Name] = now
			it.FirstSeen = now
		}
		out.Items = append(out.Items, it)
	}
	sort.Slice(out.Items, func(i, j int) bool { return out.Items[i].Name < out.Items[j].Name })
	naming.Resolve(out.Items)

	now2 := now
	for i := range snapshotRefs {
		if snapshotRefs[i].LastSeen.IsZero() {
			snapshotRefs[i].LastSeen = now2
		}
	}
	out.References = append(out.References, snapshotRefs...)

	// Ad-hoc references from the rolling window in state.
	usage := st.Usage(now, window)
	for _, u := range usage {
		ref := model.SourceRef{Kind: model.KindAdhoc, Source: "querylog", ID: Fingerprint(u.Query), Title: "ad-hoc query"}
		refs := common.FromQuery(ref, u.Query, promql.Options{})
		for i := range refs {
			refs[i].Executions = u.Executions
			refs[i].UniqueUsers = u.UniqueUsers
			refs[i].LastSeen = u.LastSeen
		}
		out.References = append(out.References, refs...)
	}
	out.Coverage.Add(model.KindAdhoc, 0)
	out.Coverage.Kinds[model.KindAdhoc] = len(usage)
	out.TotalUsers = st.TotalUsers(now, window)
	out.UsersKnown = out.TotalUsers > 0
	return out, nil
}

// mergeItem merges inventory items for the same metric from several
// backends: series add up, labels and samples are combined.
func mergeItem(m map[string]*model.Item, it *model.Item) {
	cur, ok := m[it.Name]
	if !ok {
		cp := *it
		if cp.Labels == nil {
			cp.Labels = map[string]*model.LabelInfo{}
		}
		m[it.Name] = &cp
		return
	}
	cur.Series += it.Series
	cur.SamplesPerDay += it.SamplesPerDay
	cur.BytesPerDay += it.BytesPerDay
	cur.ExistedAtMinAge = cur.ExistedAtMinAge || it.ExistedAtMinAge
	cur.AgeChecked = cur.AgeChecked && it.AgeChecked
	cur.Sample = append(cur.Sample, it.Sample...)
	cur.SampleComplete = cur.SampleComplete && it.SampleComplete
	if cur.Type == "unknown" || cur.Type == "" {
		cur.Type = it.Type
	}
	if !strings.Contains(cur.Source, it.Source) {
		cur.Source += "," + it.Source
	}
	members := map[string]bool{}
	for _, x := range cur.Members {
		members[x] = true
	}
	for _, x := range it.Members {
		if !members[x] {
			cur.Members = append(cur.Members, x)
		}
	}
	for k, v := range it.Labels {
		if _, ok := cur.Labels[k]; !ok {
			cur.Labels[k] = v
		}
	}
}

var spaces = regexp.MustCompile(`\s+`)

func normalizeQuery(q string) string { return strings.TrimSpace(spaces.ReplaceAllString(q, " ")) }

// Fingerprint identifies a normalised query.
func Fingerprint(q string) string {
	sum := sha256.Sum256([]byte(normalizeQuery(q)))
	return hex.EncodeToString(sum[:8])
}
