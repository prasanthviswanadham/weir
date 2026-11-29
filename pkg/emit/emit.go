// Package emit defines output formats for proposed rules (FR-21, FR-22,
// FR-23). Each emitter renders findings into files Weir owns.
package emit

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/prasanthviswanadham/weir/pkg/model"
)

// FileMode says how a file is written.
type FileMode string

const (
	// ModeManaged replaces the whole file; Weir owns it.
	ModeManaged FileMode = "managed"
	// ModeMarkers replaces only the text between weir:begin / weir:end
	// markers inside a user-owned file.
	ModeMarkers FileMode = "markers"
)

// File is one rendered output file, relative to the repo root.
type File struct {
	Path    string   `json:"path"`
	Content []byte   `json:"-"`
	Mode    FileMode `json:"mode"`
}

// Options are passed to Render.
type Options struct {
	// Dir is the repo directory for managed files (default "weir").
	Dir string
	// ReadExisting returns the current content of a repo file, used by
	// marker-mode emitters. ok=false when the file does not exist.
	ReadExisting func(ctx context.Context, path string) (data []byte, ok bool, err error)
	Currency     string
	// Extra holds emitter-specific options from weir.yaml.
	Extra map[string]any
}

// Emitter renders findings into config files.
type Emitter interface {
	Name() string
	// Supports reports whether the emitter can express the finding's
	// action at its placement; false comes with a reason shown in reports.
	Supports(f *model.Finding) (bool, string)
	// Render renders all supported, proposed findings. Findings are sorted
	// by ID so output is deterministic.
	Render(ctx context.Context, findings []*model.Finding, opts Options) ([]File, error)
	// Placeholders returns no-op files for `weir init`.
	Placeholders(opts Options) ([]File, error)
}

// Configurable is implemented by emitters whose Supports depends on
// output options (for example a job-to-values-path map). Configure is
// called once, before Supports or Render.
type Configurable interface {
	Configure(extra map[string]any) error
}

// Factory builds an emitter.
type Factory func() Emitter

var (
	mu        sync.RWMutex
	factories = map[string]Factory{}
)

// Register makes an emitter available.
func Register(name string, f Factory) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := factories[name]; dup {
		panic("emit: duplicate registration of " + name)
	}
	factories[name] = f
}

// New returns the named emitter.
func New(name string) (Emitter, error) {
	mu.RLock()
	f, ok := factories[name]
	mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown emitter %q (known: %v)", name, Names())
	}
	return f(), nil
}

// Names lists registered emitters.
func Names() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(factories))
	for n := range factories {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}
