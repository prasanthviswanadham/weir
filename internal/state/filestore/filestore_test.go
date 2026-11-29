package filestore

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestRoundTripAndLock(t *testing.T) {
	ctx := context.Background()
	s := New(filepath.Join(t.TempDir(), "sub", "state.json"))

	unlock, err := s.Lock(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Lock(ctx); err == nil {
		t.Fatal("second lock should fail")
	}

	st, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	st.RecordQuery("fp1", `sum(rate(x[5m]))`, now, "u1")
	st.RecordQuery("fp1", `sum(rate(x[5m]))`, now, "u2")
	st.RecordQuery("fp1", `sum(rate(x[5m]))`, now, "u1")
	st.FirstSeen["x"] = now
	if err := s.Save(ctx, st); err != nil {
		t.Fatal(err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}

	got, err := s.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	u := got.Usage(now, 30*24*time.Hour)
	if len(u) != 1 || u[0].Executions != 3 || u[0].UniqueUsers != 2 {
		t.Fatalf("usage after reload: %+v", u)
	}
	if !got.FirstSeen["x"].Equal(now) {
		t.Fatalf("firstSeen lost")
	}

	// Pruning outside the window removes the record.
	got.Prune(now.Add(40*24*time.Hour), 30*24*time.Hour)
	if len(got.Queries) != 0 {
		t.Fatalf("prune left %d queries", len(got.Queries))
	}
}
