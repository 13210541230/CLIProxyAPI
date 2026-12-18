package usage

import (
	"context"
	"sync"
	"time"
)

type stageKey struct{}
type stageData struct {
	mu     sync.Mutex
	values map[string]int64
}

func WithStages(ctx context.Context) context.Context {
	return context.WithValue(ctx, stageKey{}, &stageData{values: map[string]int64{}})
}
func Stage(ctx context.Context, name string, d time.Duration, reason string) {
	if ctx == nil {
		return
	}
	s, _ := ctx.Value(stageKey{}).(*stageData)
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if name != "" {
		if name == "ttft_ms" && s.values[name] > 0 {
			return
		}
		s.values[name] += d.Milliseconds()
	}
	if reason != "" {
		s.values[reason] = 1
	}
}
func Stages(ctx context.Context, total time.Duration) map[string]int64 {
	out := map[string]int64{"total_ms": total.Milliseconds()}
	if ctx == nil {
		return out
	}
	if s, _ := ctx.Value(stageKey{}).(*stageData); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		for k, v := range s.values {
			out[k] = v
		}
	}
	return out
}
