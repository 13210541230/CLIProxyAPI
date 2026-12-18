package intercept

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/model"
)

// KeyLimiter survives plugin reconfiguration. Only the final lifecycle event
// commits a reservation, even when the host retries with a different account.
type KeyLimiter struct {
	mu        sync.Mutex
	nextSweep time.Time
	keys      map[string]*keyWindow
	requests  map[string]*reservation
}

type keyWindow struct {
	active int
	starts []*reservation
	queue  []chan struct{}
}

type reservation struct {
	window *keyWindow
	start  time.Time
	audit  model.LimitAudit
}

func (w *keyWindow) wake() {
	if len(w.queue) > 0 {
		select {
		case w.queue[0] <- struct{}{}:
		default:
		}
	}
}

func (w *keyWindow) prune(now time.Time) {
	w.starts = slices.DeleteFunc(w.starts, func(r *reservation) bool {
		return !now.Before(r.start.Add(time.Duration(r.audit.Limit.Seconds) * time.Second))
	})
}

func (w *keyWindow) available(now time.Time, l model.Limit) (string, time.Time) {
	w.prune(now)
	if l.Concurrent > 0 && w.active >= l.Concurrent {
		return "client_key_concurrency_limited", time.Time{}
	}
	if l.Successes > 0 && len(w.starts) >= l.Successes {
		first := w.starts[0]
		return "client_key_rate_limited", first.start.Add(time.Duration(first.audit.Limit.Seconds) * time.Second)
	}
	return "", time.Time{}
}

func (g *KeyLimiter) acquire(ctx context.Context, key, id string, l model.Limit) string {
	if l.Mode != "custom" {
		return ""
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keys == nil {
		g.keys = make(map[string]*keyWindow)
		g.requests = make(map[string]*reservation)
	}
	if old := g.requests[id]; old != nil {
		if old.window == nil {
			return old.audit.Decision
		}
		return ""
	}
	arrival := time.Now()
	if !arrival.Before(g.nextSweep) {
		for name, window := range g.keys {
			if window.active == 0 && len(window.queue) == 0 {
				window.prune(arrival)
				if len(window.starts) == 0 {
					delete(g.keys, name)
				}
			}
		}
		g.nextSweep = arrival.Add(time.Minute)
	}
	w := g.keys[key]
	if w == nil {
		w = &keyWindow{}
		g.keys[key] = w
	}
	deadline := arrival.Add(time.Duration(l.Wait) * time.Second)
	r := &reservation{audit: model.LimitAudit{Limit: l}}
	g.requests[id] = r
	var ticket chan struct{}
	defer func() {
		if ticket != nil {
			w.queue = slices.DeleteFunc(w.queue, func(ch chan struct{}) bool { return ch == ticket })
			w.wake()
			r.audit.WaitMS = time.Since(arrival).Milliseconds()
		}
	}()
	for {
		now := time.Now()
		cause, next := w.available(now, l)
		if ctx.Err() != nil || (ticket != nil && !now.Before(deadline)) {
			r.audit.Decision = "client_key_queue_timeout"
			return r.audit.Decision
		}
		if cause == "" && (len(w.queue) == 0 || w.queue[0] == ticket) {
			r.start = now
			r.window = w
			r.audit.Decision = "allowed"
			if ticket != nil {
				r.audit.Decision = "waited"
			}
			w.active++
			if l.Successes > 0 {
				w.starts = append(w.starts, r)
			}
			return ""
		}
		if ticket == nil {
			if l.Queue == 0 || len(w.queue) >= l.Queue {
				if l.Queue > 0 || cause == "" {
					cause = "client_key_queue_full"
				}
				r.audit.Decision = cause
				return cause
			}
			ticket = make(chan struct{}, 1)
			w.queue = append(w.queue, ticket)
		}
		wake := deadline
		if w.queue[0] == ticket && !next.IsZero() && next.Before(wake) {
			wake = next
		}
		timer := time.NewTimer(time.Until(wake))
		g.mu.Unlock()
		select {
		case <-ticket:
		case <-timer.C:
		case <-ctx.Done():
		}
		timer.Stop()
		g.mu.Lock()
	}
}

func (g *KeyLimiter) finish(id string, success bool) *model.LimitAudit {
	g.mu.Lock()
	defer g.mu.Unlock()
	r := g.requests[id]
	if r == nil {
		return nil
	}
	delete(g.requests, id)
	w := r.window
	if w == nil {
		return &r.audit
	}
	w.active--
	w.prune(time.Now())
	r.audit.Counted = success && r.audit.Limit.Successes > 0
	if !success {
		w.starts = slices.DeleteFunc(w.starts, func(other *reservation) bool { return other == r })
	}
	for _, other := range w.starts {
		if other.audit.Counted {
			r.audit.Successes++
		}
	}
	w.wake()
	return &r.audit
}

func limitRejection(code string) Response {
	body := fmt.Sprintf(`{"error":{"type":"rate_limit_error","code":"%s","message":"当前 API Key 请求过于频繁，请在 5 秒后重试。","retry_after_seconds":5}}`, code)
	return Response{Terminate: true, StatusCode: http.StatusTooManyRequests, ResponseBody: []byte(body),
		ResponseHeaders: http.Header{"Content-Type": {"application/json"}, "Retry-After": {"5"}, "Retry-After-Ms": {"5000"}}}
}
