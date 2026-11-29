package engine

import (
	"fmt"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/internal/state/filestore"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
	"github.com/prasanthviswanadham/weir/pkg/state"
)

// GitBranchStoreFactory is set by the gitbranch package to avoid an
// import cycle between engine and delivery.
var GitBranchStoreFactory func(p deliver.Provider, branch string) state.Store

// OpenStore returns the configured state store.
func OpenStore(cfg *config.Config, repo deliver.Provider) (state.Store, error) {
	switch cfg.State.Type {
	case "file":
		return filestore.New(cfg.Resolve(cfg.State.Path)), nil
	case "none":
		return filestore.NewMem(), nil
	case "gitBranch":
		if repo == nil || GitBranchStoreFactory == nil {
			return nil, fmt.Errorf("state.type gitBranch needs a configured output.repo provider")
		}
		return GitBranchStoreFactory(repo, cfg.State.Branch), nil
	}
	return nil, fmt.Errorf("unknown state type %q", cfg.State.Type)
}
