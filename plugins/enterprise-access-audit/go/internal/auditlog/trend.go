package auditlog

import "time"

// TrendWindow uses a half-open interval within a single UTC+8 calendar day.
type TrendWindow struct {
	Names, Bindings map[string]string
	From            time.Time
	To              time.Time
}

type Trend struct {
	sampledAt  time.Time
	Today      int `json:"today"`
	todayStart int64
	From       int64              `json:"from"`
	To         int64              `json:"to"`
	Step       int64              `json:"step"`
	All        Series             `json:"all"`
	Pools      map[string]*Series `json:"pools"`
	Names      map[string]string  `json:"names"`
	bindings   map[string]string
	day        int64
	size       int
}

const daySeconds = 86400

func newTrend(window *TrendWindow) *Trend {
	if window == nil {
		return nil
	}
	from, to := window.From.Unix(), window.To.Unix()
	day := (from+8*3600)/daySeconds*daySeconds - 8*3600
	if from < 0 || to <= from || to > day+daySeconds {
		return nil
	}
	const step = 60
	sampledAt := time.Now()
	now := sampledAt.Unix()
	todayStart := (now+28800)/daySeconds*daySeconds - 28800
	return &Trend{sampledAt: sampledAt, todayStart: todayStart, Pools: make(map[string]*Series), Names: window.Names, bindings: window.Bindings, From: from, To: to, Step: step, day: day, size: int((to - from + step - 1) / step)}
}

type Series struct {
	Concurrent          [3][]int   `json:"concurrent"`
	EstimatedConcurrent bool       `json:"estimated_concurrent,omitempty"`
	DurationMS          [3][]int64 `json:"duration_ms"`
	Timed               [3][]int   `json:"timed"`
	Counts              [3][]int   `json:"counts"`
	Estimated           [3]int     `json:"estimated"`
	Active              int        `json:"active"`
	keys                map[string]struct{}
}

func (s *Series) add(index, bucket, size int, record *Record, estimated bool) {
	if s.Counts[index] == nil {
		s.Counts[index] = make([]int, size)
	}
	s.Counts[index][bucket]++
	if ms, ok := record.Stages["total_ms"]; ok && ms >= 0 {
		if s.Timed[index] == nil {
			s.Timed[index] = make([]int, size)
			s.DurationMS[index] = make([]int64, size)
		}
		s.Timed[index][bucket]++
		s.DurationMS[index][bucket] += ms
	}
	if estimated {
		s.Estimated[index]++
	}
	if index == 0 {
		if s.keys == nil {
			s.keys = make(map[string]struct{})
		}
		s.keys[record.KeyHash] = struct{}{}
		s.Active = len(s.keys)
	}
}

// Nil global counts indicate a day with no retained audit evidence.
// An explicit empty primary pool is unbound, even after a later reassignment.
func (t *Trend) observe(record *Record, matched bool) {
	if matched {
		if ms, ok := record.Stages["total_ms"]; ok && ms > 0 && ms <= int64((1<<63-1)/time.Millisecond) {
			t.observeOutstanding(record, record.CreatedAt.Add(time.Duration(ms)*time.Millisecond))
		}
	}
	ts := record.CreatedAt.Unix()
	if matched && ts >= t.todayStart && ts < t.todayStart+daySeconds {
		t.Today++
	}
	if ts < t.day-7*daySeconds || ts >= t.day+daySeconds {
		return
	}
	days := (t.day + daySeconds - 1 - ts) / daySeconds
	index := int(days)
	if days == 7 {
		index = 2
	} else if days > 1 {
		return
	}
	if t.All.Concurrent[index] == nil {
		if ms, ok := record.Stages["total_ms"]; ok && ms >= 0 {
			t.All.Concurrent[index] = make([]int, t.size)
		}
	}
	if t.All.Counts[index] == nil {
		t.All.Counts[index] = make([]int, t.size)
	}
	aligned := ts + days*daySeconds
	if !matched || aligned < t.From || aligned >= t.To {
		return
	}
	series, estimated := t.series(record)
	bucket := int((aligned - t.From) / t.Step)
	series.add(index, bucket, t.size, record, estimated)
	t.All.add(index, bucket, t.size, record, estimated)
}

func (t *Trend) series(record *Record) (*Series, bool) {
	id := t.bindings[record.KeyHash]
	estimated := record.PrimaryPoolID == nil
	if !estimated {
		id = *record.PrimaryPoolID
	}
	series := t.Pools[id]
	if series == nil {
		series = &Series{}
		t.Pools[id] = series
	}

	return series, estimated
}

// Sample [arrival, completion) at the start of every displayed minute.
// A request may have started before the window, including on the previous day.
func (t *Trend) observeOutstanding(record *Record, end time.Time) {
	start := record.CreatedAt
	if start.IsZero() || !start.Before(end) {
		return
	}
	for i, offset := range [...]int64{0, daySeconds, 7 * daySeconds} {
		first := time.Unix(t.From-offset, 0)
		if !end.After(first) || start.Unix() >= t.To-offset {
			continue
		}
		firstIndex := 0
		if start.After(first) {
			firstIndex = int((start.Sub(first)-1)/time.Minute) + 1
		}
		if firstIndex >= t.size {
			continue
		}
		series, estimated := t.series(record)
		if t.All.Concurrent[i] == nil {
			t.All.Concurrent[i] = make([]int, t.size)
		}
		if series.Concurrent[i] == nil {
			series.Concurrent[i] = make([]int, t.size)
		}
		if estimated {
			series.EstimatedConcurrent = true
		}
		for j := firstIndex; j < t.size && first.Add(time.Duration(j)*time.Minute).Before(end); j++ {
			t.All.Concurrent[i][j]++
			series.Concurrent[i][j]++
		}
	}
}
