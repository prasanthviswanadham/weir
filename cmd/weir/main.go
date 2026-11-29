// Command weir finds telemetry nobody uses and proposes a reviewed change
// to stop collecting it.
package main

import (
	"os"

	"github.com/prasanthviswanadham/weir/internal/cli"
)

func main() {
	os.Exit(cli.Execute(os.Args[1:], os.Stdout, os.Stderr))
}
