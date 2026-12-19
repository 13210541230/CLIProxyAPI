package auth

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

type dispatchQueue struct {
	mu        sync.Mutex
	tickets   []*dispatchTicket
	active    *dispatchTicket
	epoch     uint64
	nextCheck time.Time
	loads     map[string]*accountLoad
}
type dispatchTicket struct {
	key, pool string
	targets   []string
	checked   uint64
	wake      chan struct{}
}
type accountLoad struct {
	start       time.Time
	running     map[*time.Time]struct{}
	serialUntil time.Time
	thawedAt    time.Time
	completed   int64
	duration    time.Duration
	intervals   [][2]time.Time
}
type busyPick struct {
	response pluginapi.SchedulerPickResponse
}

func (*busyPick) Error() string { return "eligible accounts occupied" }

type executionLease struct {
	limit   int
	id      string
	release func()
}
type leaseKey struct{}

func (l *executionLease) clear() {
	if l.release != nil {
		l.release()
		l.release = nil
	}
}
func withLease(ctx context.Context) (context.Context, *executionLease) {
	l := &executionLease{}
	return context.WithValue(ctx, leaseKey{}, l), l
}

// Only the oldest unchecked ticket can run policy selection. Neither the queue
// mutex nor the manager lock is held across the scheduler call.
func (q *dispatchQueue) signal() {
	if q.active != nil {
		return
	}
	for _, t := range q.tickets {
		if t.checked != q.epoch || t.targets == nil {
			select {
			case t.wake <- struct{}{}:
			default:
			}
			return
		}
	}
}
func (q *dispatchQueue) remove(t *dispatchTicket) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.active == t {
		q.active = nil
	}
	if i := slices.Index(q.tickets, t); i >= 0 {
		q.tickets = slices.Delete(q.tickets, i, i+1)
	}
	q.signal()
}
func queueReject(ctx context.Context, code string) error {
	usage.Stage(ctx, "", 0, code)
	d := 5 * time.Second
	return wrapRequestStopError(withTrustedRetryAfter(&Error{Code: code, HTTPStatus: 429, Message: "账号池繁忙，请在 5 秒后重试。"}, &d))
}
func (q *dispatchQueue) wait(ctx context.Context, key string, attempt func() (*busyPick, error)) error {
	start := time.Now()
	var prior time.Duration
	if scope := transientScope(ctx); scope != nil {
		scope.mu.Lock()
		prior = scope.queueWait
		scope.mu.Unlock()
	}
	deadline := start.Add(30 * time.Second)
	t := &dispatchTicket{key: key, wake: make(chan struct{}, 1)}
	q.mu.Lock()
	q.tickets = append(q.tickets, t)
	q.signal()
	q.mu.Unlock()
	defer q.remove(t)
	defer func() {
		elapsed := time.Since(start)
		if scope := transientScope(ctx); scope != nil && t.targets != nil {
			scope.mu.Lock()
			scope.queueWait += elapsed
			scope.mu.Unlock()
		}
		usage.Stage(ctx, "pool_ms", elapsed, "")
	}()
	for {
		timer := time.NewTimer(min(time.Until(deadline), time.Second))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
			q.mu.Lock()
			if !time.Now().Before(q.nextCheck) {
				q.nextCheck = time.Now().Add(time.Second)
				q.epoch++
				q.signal()
			}
			q.mu.Unlock()
			if !time.Now().Before(deadline) {
				return queueReject(ctx, "account_pool_queue_timeout")
			}
			continue
		case <-t.wake:
			timer.Stop()
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !time.Now().Before(deadline) {
			return queueReject(ctx, "account_pool_queue_timeout")
		}
		q.mu.Lock()
		var first *dispatchTicket
		for _, w := range q.tickets {
			if w.targets == nil || w.checked != q.epoch {
				first = w
				break
			}
		}
		if first != t || q.active != nil {
			q.mu.Unlock()
			continue
		}
		q.active = t
		t.checked = q.epoch
		q.mu.Unlock()
		busy, err := attempt()
		if busy == nil || err != nil {
			return err
		}
		r := busy.response
		if r.QueueOff {
			return queueReject(ctx, "account_pool_queue_disabled")
		}
		if r.QueueSeconds <= 0 {
			r.QueueSeconds = 30
		}
		if r.QueueMax <= 0 {
			r.QueueMax = 20
		}
		if r.QueueKeyMax <= 0 {
			r.QueueKeyMax = 3
		}
		deadline = start.Add(time.Duration(r.QueueSeconds)*time.Second - prior)
		q.mu.Lock()
		total, perKey := 0, 0
		for _, w := range q.tickets {
			if w == t {
				break
			}
			if w.targets != nil && w.pool == r.QueuePool {
				total++
				if w.key == key && key != "" {
					perKey++
				}
			}
		}
		if total >= r.QueueMax || perKey >= r.QueueKeyMax {
			q.mu.Unlock()
			if perKey >= r.QueueKeyMax {
				return queueReject(ctx, "account_pool_key_queue_full")
			}
			return queueReject(ctx, "account_pool_queue_full")
		}
		t.targets = r.QueueBusy
		t.pool = r.QueuePool
		q.active = nil
		q.signal()
		q.mu.Unlock()
	}
}

func (m *Manager) reserveExecution(id string) func() {
	return m.reserveSlots(id, 1)
}

// A missing capacity signal keeps older schedulers on a single slot.
func (m *Manager) reserveSlots(id string, limit int) func() {
	q := &m.dispatch
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loads == nil {
		q.loads = map[string]*accountLoad{}
	}
	l := q.loads[id]
	if l == nil {
		l = &accountLoad{}
		q.loads[id] = l
	}
	start := time.Now()
	if limit < 1 || limit > 1000 || l.serialUntil.After(start) {
		limit = 1
	}
	if len(l.running) >= limit {
		return nil
	}
	if l.running == nil {
		l.running = map[*time.Time]struct{}{}
	}
	if len(l.running) == 0 {
		l.start = start
	}
	l.running[&start] = struct{}{}
	m.accountExecutions.Store(id, len(l.running))
	return sync.OnceFunc(func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		now := time.Now()
		l.completed++
		l.duration += now.Sub(start)
		delete(l.running, &start)
		if len(l.running) == 0 {
			// Measure the union of occupied intervals, even when executions overlap.
			l.intervals = append(l.intervals, [2]time.Time{l.start, now})
			l.trim(now)
			l.start = time.Time{}
			m.accountExecutions.Delete(id)
		} else {
			m.accountExecutions.Store(id, len(l.running))
		}
		q.epoch++
		q.signal()
	})
}

func (m *Manager) protectRecovery(id string, until time.Time) {
	q := &m.dispatch
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.loads == nil {
		q.loads = map[string]*accountLoad{}
	}
	if q.loads[id] == nil {
		q.loads[id] = &accountLoad{}
	}
	if until.After(q.loads[id].thawedAt) {
		q.loads[id].thawedAt = until
		q.loads[id].serialUntil = until.Add(10 * time.Minute)
	}
}

func (l *accountLoad) trim(now time.Time) {
	for len(l.intervals) > 0 && l.intervals[0][1].Before(now.Add(-time.Minute)) {
		l.intervals = l.intervals[1:]
	}
}
func (m *Manager) DispatchLoad(id string) map[string]any {
	q := &m.dispatch
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	l := q.loads[id]
	if l == nil {
		l = &accountLoad{}
	}
	l.trim(now)
	var occupied, running, avg time.Duration
	if l.completed > 0 {
		avg = l.duration / time.Duration(l.completed)
	}
	if !l.start.IsZero() {
		for t := range l.running {
			running = max(running, now.Sub(*t))
		}
		occupied = min(time.Minute, now.Sub(l.start))
	}
	for _, v := range l.intervals {
		occupied += min(v[1].Sub(v[0]), v[1].Sub(now.Add(-time.Minute)))
	}
	waiting := 0
	pools := map[string]int{}
	callers := map[string]int{}
	for _, t := range q.tickets {
		if t.targets != nil {
			pools[t.pool]++
			if len(t.key) == 8 || len(t.key) == 64 {
				if _, err := hex.DecodeString(t.key); err == nil {
					callers[t.key[:8]]++
				}
			}
		}
		if slices.Contains(t.targets, id) {
			waiting++
		}
	}
	serialUntil := ""
	if l.serialUntil.After(now) {
		serialUntil = l.serialUntil.UTC().Format(time.RFC3339Nano)
	}
	thawedAt := ""
	if l.thawedAt.After(now.Add(-24 * time.Hour)) {
		thawedAt = l.thawedAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{"thawed_at": thawedAt, "queue_callers": callers, "serial_until": serialUntil, "executions": len(l.running), "queues": pools, "active": !l.start.IsZero(), "running_ms": running.Milliseconds(), "waiting": waiting, "busy_pct": int(100 * occupied / time.Minute), "avg_ms": avg.Milliseconds(), "eta_ms": max(0, avg*time.Duration(waiting)-running).Milliseconds()}
}

func (m *Manager) pickForExecution(ctx context.Context, providers []string, model string, opts executor.Options, tried map[string]struct{}) (a *Auth, e ProviderExecutor, p string, err error) {
	if !m.CodexAccountProtectionEnabled(providers) {
		return m.pickNextMixed(ctx, providers, model, opts, tried)
	}
	lease := ctx.Value(leaseKey{}).(*executionLease)
	key, _ := opts.Metadata["quota_key_hash"].(string)
	start := time.Now()
	err = m.dispatch.wait(ctx, key, func() (*busyPick, error) {
		if opts.Metadata["pool_portable"] == true {
			elapsed := time.Since(start)
			opts.Metadata["pool_wait_ms"] = elapsed.Milliseconds()
			opts.Metadata["pool_grace_elapsed"] = elapsed >= 3*time.Second
		}
		lease.limit = 1
		var pickErr error
		a, e, p, pickErr = m.pickNextMixed(ctx, providers, model, opts, tried)
		var busy *busyPick
		if errors.As(pickErr, &busy) {
			return busy, nil
		}
		if pickErr != nil || a == nil || a.AuthKind() != AuthKindOAuth {
			return nil, pickErr
		}
		lease.id = a.ID
		lease.release = m.reserveSlots(a.ID, lease.limit)
		if lease.release == nil {
			return &busyPick{pluginapi.SchedulerPickResponse{QueueBusy: []string{a.ID}}}, nil
		}
		return nil, nil
	})
	return
}
