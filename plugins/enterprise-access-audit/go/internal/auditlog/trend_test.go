package auditlog

import (
	"context"
	"testing"
	"time"
)

func TestTrendSnapshotsAndMissingDays(t *testing.T) {
	start := time.Date(2026, 12, 21, 0, 0, 0, 0, time.FixedZone("UTC+8", 28800))
	trend := newTrend(&TrendWindow{From: start, To: start.Add(time.Hour), Bindings: map[string]string{"a": "new", "b": "new"}})
	old, unbound := "old", ""
	entry := mergeFinal(mergeDraft(Record{PrimaryPoolID: &old, KeyHash: "a", CreatedAt: start}, Record{PrimaryPoolID: &unbound, KeyHash: "a", CreatedAt: start}), Record{PrimaryPoolID: &unbound})
	for _, row := range []Record{entry, entry, {KeyHash: "b", CreatedAt: start.Add(time.Minute), PrimaryPoolID: &unbound},
		{KeyHash: "a", CreatedAt: start.Add(-24 * time.Hour)}, {KeyHash: "b", CreatedAt: start.Add(time.Hour)},
		{KeyHash: "a", CreatedAt: start.Add(-48 * time.Hour)}} {
		trend.observe(&row, true)
	}
	trend.observe(&Record{KeyHash: "c", CreatedAt: start}, false)
	if trend.All.Counts[0][0] != 2 || trend.All.Active != 2 || trend.All.Counts[2] != nil || trend.All.Estimated != [3]int{0, 1, 0} {
		t.Fatalf("totals: %+v", trend.All)
	}
	if trend.Pools["old"].Active != 1 || trend.Pools["old"].Counts[0][0] != 2 || trend.Pools[""].Counts[0][1] != 1 || trend.Pools["new"].Counts[1][0] != 1 {
		t.Fatalf("pools: %+v", trend.Pools)
	}
	trend.observe(&Record{KeyHash: "a", CreatedAt: start.Add(-7*24*time.Hour + time.Minute)}, true)
	if trend.All.Counts[2][1] != 1 {
		t.Fatal("weekday alignment")
	}
}

func TestMinuteSeriesAndIndependentToday(t *testing.T) {
	start := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	trend := newTrend(&TrendWindow{From: start, To: start.Add(24 * time.Hour)})
	trend.todayStart = start.Add(48 * time.Hour).Unix()
	pool := "alpha"
	for _, ms := range []int64{1200, 0, -1, 600} {
		trend.observe(&Record{CreatedAt: start.Add(59 * time.Second), PrimaryPoolID: &pool, Stages: map[string]int64{"total_ms": ms}}, true)
	}
	trend.observe(&Record{CreatedAt: start.Add(time.Minute), PrimaryPoolID: &pool}, true)
	trend.observe(&Record{CreatedAt: start.Add(48 * time.Hour)}, true)
	trend.observe(&Record{CreatedAt: start.Add(48 * time.Hour)}, false)
	if trend.Today != 1 || trend.Step != 60 {
		t.Fatal("today or interval", trend.Today, trend.Step)
	}
	for _, s := range []*Series{&trend.All, trend.Pools[pool]} {
		if len(s.Counts[0]) != 1440 || s.Counts[0][0] != 4 || s.Counts[0][1] != 1 || s.Timed[0][0] != 3 || s.DurationMS[0][0] != 1800 || s.Timed[0][1] != 0 {
			t.Fatal("incorrect minute counts or latency")
		}
	}
}

func TestConcurrencySamplesHalfOpenIntervals(t *testing.T) {
	start := time.Date(2026, 12, 20, 16, 0, 0, 0, time.UTC)
	tr := newTrend(&TrendWindow{From: start, To: start.Add(3*time.Minute + time.Second), Bindings: map[string]string{"b": "B"}})
	add := func(at time.Time, ms int64, match bool, key string) {
		tr.observe(&Record{KeyHash: key, CreatedAt: at, Stages: map[string]int64{"total_ms": ms}}, match)
	}
	add(start.Add(-20*time.Second), 80000, true, "a")
	add(start.Add(50*time.Second), 80000, true, "b")
	add(start.Add(time.Minute), 60000, true, "a")
	add(start.Add(time.Minute+time.Nanosecond), 1000, true, "a")
	add(start, 200000, false, "a")
	add(start.Add(-24*time.Hour), 1000, true, "b")
	add(start.Add(-7*24*time.Hour-time.Second), 2000, true, "b")
	add(start, 0, true, "a")
	for i, want := range []int{1, 2, 1, 0} {
		if tr.All.Concurrent[0][i] != want {
			t.Fatalf("point %d: %v", i, tr.All.Concurrent)
		}
	}
	if tr.Pools["B"].Concurrent[0][1] != 1 || tr.All.Concurrent[1][0] != 1 || tr.All.Concurrent[2][0] != 1 || !tr.Pools["B"].EstimatedConcurrent {
		t.Fatal("pool or comparison mismatch")
	}
}

func TestPendingAndFinalizedConcurrency(t *testing.T) {
	ctx := context.Background()
	l, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	start := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Minute)
	r := Record{RequestID: "test", KeyHash: "abcdef12", CreatedAt: start.Add(-time.Second), Model: "test", Outcome: "pending"}
	if err := l.UpsertDraft(ctx, r, 100); err != nil {
		t.Fatal(err)
	}
	filter := Filter{Trend: &TrendWindow{From: start, To: start.Add(time.Minute)}}
	page, err := l.List(ctx, filter, 1, 10)
	if err != nil || page.Total != 0 || page.Trend.All.Concurrent[0][0] != 1 || page.Trend.All.Timed[0] != nil {
		t.Fatal("pending", err)
	}
	r.Outcome = "succeeded"
	r.Stages = map[string]int64{"total_ms": 2000}
	if err := l.Finalize(ctx, r, false, 100); err != nil {
		t.Fatal(err)
	}
	page, err = l.List(ctx, filter, 1, 10)
	if err != nil || page.Total != 1 || page.Trend.All.Concurrent[0][0] != 1 {
		t.Fatal("finalized", err)
	}
}
