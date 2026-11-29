package model

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strings"
)

// idScheme is bumped only together with a state migration that maps old
// IDs to new ones, so upgrades never duplicate pull requests.
const idScheme = "v1"

// FindingID returns the stable ID of a finding: the same item and the same
// action always produce the same ID across runs (FR-26, FR-41, FR-48).
func FindingID(signal Signal, metric string, a Action) string {
	remove := append([]string(nil), a.Remove...)
	sort.Strings(remove)
	parts := []string{idScheme, string(signal), metric, string(a.Kind), strings.Join(remove, ",")}
	if a.Kind == ActionDownsample {
		parts = append(parts, a.Interval.String())
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return "WEIR-" + hex.EncodeToString(sum[:])[:6]
}
