package auditlog

import (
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
