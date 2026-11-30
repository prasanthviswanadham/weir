package cli

import (
	"github.com/spf13/cobra"

	"github.com/prasanthviswanadham/weir/internal/config"
	"github.com/prasanthviswanadham/weir/pkg/deliver"
)

// addPipelineCommands registers the analysis and delivery commands.
func addPipelineCommands(root *cobra.Command, g *globals) {
	root.AddCommand(
		newInventoryCmd(g), newAnalyzeCmd(g), newExplainCmd(g), newPlanCmd(g), newInitCmd(g),
		newProposeCmd(g), newUICmd(g), newVerifyCmd(g), newRevertCmd(g), newCheckCmd(g), newRunCmd(g),
	)
}

// openProvider returns the Git provider for output.repo, or nil.
var openProvider = func(cfg *config.Config, g *globals) (deliver.Provider, error) { return nil, nil }
