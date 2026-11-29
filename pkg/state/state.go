// Package state defines what Weir remembers between runs and the store
// interface that persists it. State holds aggregates only: never label
// values, and query text only while it is inside the usage window.
package state

import (
	"context"
	"sort"
	"time"
)

// SchemaVersion is the current state schema.
const SchemaVersion = 1

// DayCount is the usage of one query on one day.
type DayCount struct {
	Executions int64    `json:"executions"`
	Users      []string `json:"users,omitempty"` // hashed identities
}

// QueryRecord is one distinct ad-hoc query seen in a query log.
type QueryRecord struct {
	Query    string               `json:"query"`
	LastSeen time.Time            `json:"lastSeen"`
	Days     map[string]*DayCount `json:"days"` // key: YYYY-MM-DD (UTC)
}

// FindingSnapshot records a finding as proposed in a PR, for verification.
type FindingSnapshot struct {
	ID           string  `json:"id"`
	Metric       string  `json:"metric"`
	Action       string  `json:"action"`
	SeriesBefore int64   `json:"seriesBefore"`
	SeriesAfter  int64   `json:"seriesAfterExpected"`
	Saving       float64 `json:"saving"`
}

// PRRecord tracks one Weir pull request.
type PRRecord struct {
	Provider   string            `json:"provider"`
	Repo       string            `json:"repo"`
	Number     int               `json:"number"`
	URL        string            `json:"url"`
	Branch     string            `json:"branch"`
	OpenedAt   time.Time         `json:"openedAt"`
	UpdatedAt  time.Time         `json:"updatedAt"`
	MergedAt   *time.Time        `json:"mergedAt,omitempty"`
	ClosedAt   *time.Time        `json:"closedAt,omitempty"`
	VerifiedAt *time.Time        `json:"verifiedAt,omitempty"`
	RevertedBy int               `json:"revertedBy,omitempty"`
	Findings   []FindingSnapshot `json:"findings"`
	// RealisedSaving is set by verify.
	RealisedSaving float64 `json:"realisedSaving,omitempty"`
}

// Baseline is the waste level the CI ratchet compares against (FR-48).
type Baseline struct {
	At           time.Time `json:"at"`
	WasteMonthly float64   `json:"wasteMonthly"`
	TotalMonthly float64   `json:"totalMonthly"`
	FindingIDs   []string  `json:"findingIds"`
}

// State is everything persisted between runs.
type State struct {
	Version int `json:"version"`
	// Queries is keyed by a fingerprint of the normalised query.
	Queries map[string]*QueryRecord `json:"queries"`
	// FirstSeen is when Weir first saw each metric.
	FirstSeen map[string]time.Time `json:"firstSeen"`
	// LastRun is the last successful run per task (collect, snapshot...).
	LastRun map[string]time.Time `json:"lastRun"`
	// Cursors is the incremental read position per source name.
	Cursors map[string]time.Time `json:"cursors"`
	PRs     []*PRRecord          `json:"prs"`
	// Snoozed findings are not proposed again until the time given.
	Snoozed  map[string]time.Time `json:"snoozed"`
	Baseline *Baseline            `json:"baseline,omitempty"`
}

// New returns an empty state.
func New() *State {
	s := &State{Version: SchemaVersion}
	s.ensure()
	return s
}

// ensure initialises nil maps after decoding.
func (s *State) ensure() {
	if s.Queries == nil {
		s.Queries = map[string]*QueryRecord{}
	}
	if s.FirstSeen == nil {
		s.FirstSeen = map[string]time.Time{}
	}
	if s.LastRun == nil {
		s.LastRun = map[string]time.Time{}
	}
	if s.Cursors == nil {
		s.Cursors = map[string]time.Time{}
	}
	if s.Snoozed == nil {
		s.Snoozed = map[string]time.Time{}
	}
	if s.Version == 0 {
		s.Version = SchemaVersion
	}
}

// Normalize prepares a decoded state for use. Stores call it after Load.
func (s *State) Normalize() { s.ensure() }

// Day returns the UTC day key for t.
func Day(t time.Time) string { return t.UTC().Format("2006-01-02") }

// RecordQuery adds one execution of query at t by userHash.
func (s *State) RecordQuery(fingerprint, query string, t time.Time, userHash string) {
	s.ensure()
	rec, ok := s.Queries[fingerprint]
	if !ok {
		rec = &QueryRecord{Query: query, Days: map[string]*DayCount{}}
		s.Queries[fingerprint] = rec
	}
	if t.After(rec.LastSeen) {
		rec.LastSeen = t
	}
	d := Day(t)
	dc, ok := rec.Days[d]
	if !ok {
		dc = &DayCount{}
		rec.Days[d] = dc
	}
	dc.Executions++
	if userHash != "" {
		i := sort.SearchStrings(dc.Users, userHash)
		if i == len(dc.Users) || dc.Users[i] != userHash {
			dc.Users = append(dc.Users, "")
			copy(dc.Users[i+1:], dc.Users[i:])
			dc.Users[i] = userHash
		}
	}
}

// Prune drops query usage older than the window (FR-7) and expired snoozes.
func (s *State) Prune(now time.Time, window time.Duration) {
	s.ensure()
	cutoff := Day(now.Add(-window))
	for fp, rec := range s.Queries {
		for d := range rec.Days {
			if d < cutoff {
				delete(rec.Days, d)
			}
		}
		if len(rec.Days) == 0 {
			delete(s.Queries, fp)
		}
	}
	for id, until := range s.Snoozed {
		if now.After(until) {
			delete(s.Snoozed, id)
		}
	}
}

// QueryUsage is the aggregated usage of one query over the window.
type QueryUsage struct {
	Query       string
	Executions  int64
	UniqueUsers int
	LastSeen    time.Time
}

// Usage aggregates every recorded query over the window.
func (s *State) Usage(now time.Time, window time.Duration) []QueryUsage {
	s.ensure()
	cutoff := Day(now.Add(-window))
	out := make([]QueryUsage, 0, len(s.Queries))
	for _, rec := range s.Queries {
		u := QueryUsage{Query: rec.Query, LastSeen: rec.LastSeen}
		users := map[string]struct{}{}
		for d, dc := range rec.Days {
			if d < cutoff {
				continue
			}
			u.Executions += dc.Executions
			for _, h := range dc.Users {
				users[h] = struct{}{}
			}
		}
		u.UniqueUsers = len(users)
		if u.Executions > 0 {
			out = append(out, u)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Query < out[j].Query })
	return out
}

// TotalUsers counts distinct users across all queries in the window.
func (s *State) TotalUsers(now time.Time, window time.Duration) int {
	cutoff := Day(now.Add(-window))
	users := map[string]struct{}{}
	for _, rec := range s.Queries {
		for d, dc := range rec.Days {
			if d < cutoff {
				continue
			}
			for _, h := range dc.Users {
				users[h] = struct{}{}
			}
		}
	}
	return len(users)
}

// OpenPR returns the most recent PR record that is still open on branch.
func (s *State) OpenPR(branch string) *PRRecord {
	for i := len(s.PRs) - 1; i >= 0; i-- {
		p := s.PRs[i]
		if p.Branch == branch && p.MergedAt == nil && p.ClosedAt == nil {
			return p
		}
	}
	return nil
}

// PR returns the record for a PR number, or nil.
func (s *State) PR(number int) *PRRecord {
	for _, p := range s.PRs {
		if p.Number == number {
			return p
		}
	}
	return nil
}

// Store persists State.
type Store interface {
	// Lock takes an exclusive lock for the duration of a run.
	Lock(ctx context.Context) (unlock func() error, err error)
	Load(ctx context.Context) (*State, error)
	Save(ctx context.Context, s *State) error
}
