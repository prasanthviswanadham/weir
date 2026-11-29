// Package all registers every built-in source.
package all

import (
	_ "github.com/prasanthviswanadham/weir/internal/source/collector"
	_ "github.com/prasanthviswanadham/weir/internal/source/exec"
	_ "github.com/prasanthviswanadham/weir/internal/source/grafana"
	_ "github.com/prasanthviswanadham/weir/internal/source/manual"
	_ "github.com/prasanthviswanadham/weir/internal/source/perses"
	_ "github.com/prasanthviswanadham/weir/internal/source/prometheus"
	_ "github.com/prasanthviswanadham/weir/internal/source/querylog"
	_ "github.com/prasanthviswanadham/weir/internal/source/rules"
	_ "github.com/prasanthviswanadham/weir/internal/source/slo"
)
