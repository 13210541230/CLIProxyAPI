package auditlog

import "time"

// TrendWindow uses a half-open interval within a single UTC+8 calendar day.
type TrendWindow struct {
	Names, Bindings map[string]string
	From            time.Time
	To              time.Time
}

type Trend struct {
	From     int64              `json:"from"`
	To       int64              `json:"to"`
	Step     int64              `json:"step"`
	All      Series             `json:"all"`
	Pools    map[string]*Series `json:"pools"`
	Names    map[string]string  `json:"names"`
	bindings map[string]string
	day      int64
	size     int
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
	step := int64(60)
	switch {
	case to-from > 6*3600:
		step = 900
	case to-from > 2*3600:
		step = 300
	}
	return &Trend{Pools: make(map[string]*Series), Names: window.Names, bindings: window.Bindings, From: from, To: to, Step: step, day: day, size: int((to - from + step - 1) / step)}
}

type Series struct {
	Counts    [3][]int `json:"counts"`
	Estimated [3]int   `json:"estimated"`
	Active    int      `json:"active"`
	keys      map[string]struct{}
}

func (s *Series) add(index, bucket, size int, key string, estimated bool) {
	if s.Counts[index] == nil {
		s.Counts[index] = make([]int, size)
	}
	s.Counts[index][bucket]++
	if estimated {
		s.Estimated[index]++
	}
	if index == 0 {
		if s.keys == nil {
			s.keys = make(map[string]struct{})
		}
		s.keys[key] = struct{}{}
		s.Active = len(s.keys)
	}
}

// Nil global counts indicate a day with no retained audit evidence.
// An explicit empty primary pool is unbound, even after a later reassignment.
func (t *Trend) observe(record *Record, matched bool) {
	ts := record.CreatedAt.Unix()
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
	if t.All.Counts[index] == nil {
		t.All.Counts[index] = make([]int, t.size)
	}
	aligned := ts + days*daySeconds
	if !matched || aligned < t.From || aligned >= t.To {
		return
	}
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
	bucket := int((aligned - t.From) / t.Step)
	series.add(index, bucket, t.size, record.KeyHash, estimated)
	t.All.add(index, bucket, t.size, record.KeyHash, estimated)
}
