// Package source defines the plug-in interface for usage and inventory
// sources (FR-10). Every backend or format Weir reads is a Source.
package source

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// Spec is one entry under `sources:` in weir.yaml. Common fields are
// decoded here; plug-in specific fields are decoded by the plug-in.
type Spec struct {
	Type     string
	Name     string
	Required bool
	node     yaml.Node
}

// UnmarshalYAML keeps the raw node so the plug-in can decode its options.
func (s *Spec) UnmarshalYAML(n *yaml.Node) error {
	var common struct {
		Type     string `yaml:"type"`
		Name     string `yaml:"name"`
		Required bool   `yaml:"required"`
	}
	if err := n.Decode(&common); err != nil {
		return err
	}
	s.Type, s.Name, s.Required = common.Type, common.Name, common.Required
	if s.Name == "" {
		s.Name = s.Type
	}
	s.node = *n
	return nil
}

// Decode decodes the plug-in specific options into v. Unknown fields are
// rejected so that typos (and inline secrets) fail loudly.
func (s Spec) Decode(v any) error {
	if s.node.Kind == 0 {
		return nil
	}
	return decodeStrict(&s.node, v)
}

// NewSpec builds a Spec from a raw YAML document (used by tests and the
// exec/manual plug-ins).
func NewSpec(doc string) (Spec, error) {
	var s Spec
	err := yaml.Unmarshal([]byte(doc), &s)
	return s, err
}

// Request is passed to every Collect call.
type Request struct {
	Now    time.Time
	Window time.Duration
	MinAge time.Duration
	// Since is the start for incremental sources (query logs). Zero means
	// "from Now-Window".
	Since time.Time
}

// Batch is what a source returns.
type Batch struct {
	Items       []model.Item
	References  []model.Reference
	QueryEvents []model.QueryEvent
	Coverage    map[model.SourceKind]int
	Collector   *model.CollectorTopology
	Warnings    []string
}

// Count increments a coverage counter.
func (b *Batch) Count(k model.SourceKind, n int) {
	if b.Coverage == nil {
		b.Coverage = map[model.SourceKind]int{}
	}
	b.Coverage[k] += n
}

// Warn records a non-fatal problem.
func (b *Batch) Warn(format string, args ...any) {
	b.Warnings = append(b.Warnings, fmt.Sprintf(format, args...))
}

// Phase says which run task a source belongs to.
type Phase string

const (
	// PhaseSnapshot sources are read in full each time (dashboards, rules).
	PhaseSnapshot Phase = "snapshot"
	// PhaseIncremental sources are read since the last cursor (query logs).
	PhaseIncremental Phase = "incremental"
)

// Source is the plug-in interface.
type Source interface {
	Name() string
	Type() string
	Phase() Phase
	Collect(ctx context.Context, req Request) (*Batch, error)
}

// Env carries shared dependencies for factories.
type Env struct {
	// BaseDir resolves relative file paths (directory of weir.yaml).
	BaseDir string
	HTTP    *http.Client
	Logger  *slog.Logger
	// ReadRepoFile reads a file from the output config repo, when one is
	// configured. It returns ok=false when the file does not exist.
	ReadRepoFile func(ctx context.Context, path string) (data []byte, ok bool, err error)
}

// Factory builds a Source from its spec.
type Factory func(spec Spec, env Env) (Source, error)

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes a source type available. It panics on duplicates.
func Register(typ string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[typ]; dup {
		panic("source: duplicate registration of " + typ)
	}
	factories[typ] = f
}

// New builds a Source for spec.
func New(spec Spec, env Env) (Source, error) {
	mu.RLock()
	f, ok := factories[spec.Type]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown source type %q (known: %v)", spec.Type, Types())
	}
	return f(spec, env)
}

// Types lists registered source types.
func Types() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for t := range factories {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
