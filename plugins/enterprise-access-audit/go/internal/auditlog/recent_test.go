package auditlog

import (
	"testing"
	"time"
)

func TestRecentClientOutcomes(t *testing.T) {
	now := time.Unix(1800000000, 0)
	rows := []Record{
		{CreatedAt: now, Outcome: "pending"},
		{CreatedAt: now, Outcome: "failed", StatusCode: 200},
		{CreatedAt: now.Add(-5 * time.Minute), Outcome: "succeeded"},
		{CreatedAt: now.Add(-10 * time.Minute), Outcome: "canceled"},
		{CreatedAt: now.Add(-30 * time.Minute), Outcome: "rejected"},
		{CreatedAt: now.Add(-60 * time.Minute), Outcome: "succeeded"},
		{CreatedAt: now.Add(-60*time.Minute - time.Second), Outcome: "failed"},
	}
	got := recentOutcomes(rows, now)
	for window, want := range map[int]WindowCount{5: {1, 2}, 10: {1, 3}, 30: {1, 4}, 60: {2, 5}} {
		if got[window] != want {
			t.Errorf("window %d: got %+v, want %+v", window, got[window], want)
		}
	}
}
