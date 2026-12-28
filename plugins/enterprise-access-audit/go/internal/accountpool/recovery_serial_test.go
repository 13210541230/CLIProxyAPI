package accountpool

import (
	"sync"
	"testing"
	"time"
)

func TestRecoveryAccountUsesSerialAdmissionAfterReturningActive(t *testing.T) {
	current := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	sleepStarted := make(chan struct{}, 1)
	releaseSleep := make(chan struct{})
	e := NewEngine(time.Second, 30*time.Millisecond, nil)
	e.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return current
	}, func(delay time.Duration) {
		select {
		case sleepStarted <- struct{}{}:
		default:
		}
		<-releaseSleep
		mu.Lock()
		current = current.Add(delay)
		mu.Unlock()
	})
	e.Configure(map[string]Limit{"acct": {Max: 5}})
	e.ObserveCandidateStates([]schedulerAuthCandidate{{ID: "acct", Status: "error"}})
	e.ObserveCandidateStates([]schedulerAuthCandidate{{ID: "acct", Status: "active"}})

	if code, _, _, admitted := e.Admit("first", "acct", "caller-a"); code != "" || !admitted {
		t.Fatalf("first admission = %q admitted=%v, want admitted", code, admitted)
	}
	result := make(chan bool, 1)
	go func() {
		_, _, _, admitted := e.Admit("second", "acct", "caller-b")
		result <- admitted
	}()
	select {
	case <-sleepStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("second recovery request never entered the queue")
	}
	state := e.Snapshot("acct")
	if state.Active != 1 || state.Waiting != 1 || !state.SerialRecovery {
		t.Fatalf("recovery state = %+v, want active=1 waiting=1 serial recovery", state)
	}
	e.Complete("first")
	close(releaseSleep)
	select {
	case admitted := <-result:
		if !admitted {
			t.Fatal("queued recovery request was rejected after the slot was released")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued recovery request did not drain")
	}
}

func TestPortablePoolAffinity(t *testing.T) {
	for _, mode := range []string{"busy", "disabled", "quota", "retry", "stateful", "foreign", "full", "green", "global", "global-stateful", "retired", "retired-stateful", "retired-busy", "cooling-stateful"} {
		t.Run(mode, func(t *testing.T) {
			policy := mustPolicy(t, []Pool{{ID: "main", Name: "Main", Enabled: true}, {ID: "other", Name: "Other", Enabled: true}},
				[]Member{{PoolID: "main", AuthID: "a", Enabled: true}, {PoolID: "main", AuthID: "b", Enabled: true}, {PoolID: "other", AuthID: "c", Enabled: true}},
				[]Binding{{APIKeyHash: "abcd1234", PoolID: "main", CrossPoolExempt: true}})
			svc := newLayeredService(t, true, &policy)
			if mode == "global" || mode == "global-stateful" {
				svc = newLayeredService(t, true, nil)
			}
			svc.engine.Configure(map[string]Limit{"a": {Max: 3}, "b": {Max: 3}})
			meta := map[string]any{metadataKeyHash: "abcd1234", "pool_portable": true}
			req := schedulerPickRequest{Provider: "codex", Options: schedulerOptions{Headers: map[string][]string{"x-session-id": {"conversation"}}, Metadata: meta}, Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}}
			if mode == "green" {
				meta["pool_serial_until"] = map[string]any{"a": time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
				req.Candidates = append(req.Candidates, oauthCandidate("b", 0))
				if got := svc.Pick(req); got.AuthID != "b" {
					t.Fatalf("new session on recovering account: %+v", got)
				}
				return
			}
			if got := svc.Pick(req); got.AuthID != "a" {
				t.Fatalf("initial: %+v", got)
			}
			req.Candidates = append(req.Candidates, oauthCandidate("b", 0), oauthCandidate("c", 100))
			switch mode {
			case "retired", "retired-stateful", "retired-busy", "cooling-stateful":
				req.Candidates = req.Candidates[1:]
				active := map[string]any{"b": true, "c": true}
				meta["pool_enabled_auths"] = active
				meta["pool_portable"] = false
				if mode == "cooling-stateful" {
					active["a"] = true
					if got := svc.Pick(req); got.HTTPStatus != 503 || got.AuthID != "" {
						t.Fatalf("cooling misclassified: %+v", got)
					}
					return
				}
				if mode == "retired-stateful" {
					if got := svc.Pick(req); got.HTTPStatus != 400 || got.Retryable || got.ErrorCode != "session_restart_required" || got.AuthID != "" {
						t.Fatalf("unsafe continuation: %+v", got)
					}
				}
				meta["pool_portable"] = true
				if mode == "retired-busy" {
					meta["pool_busy_accounts"] = map[string]any{"b": true}
					if got := svc.Pick(req); len(got.QueueBusy) != 1 || got.QueueBusy[0] != "b" {
						t.Fatalf("missing primary queue: %+v", got)
					}
					delete(meta, "pool_busy_accounts")
				}
				meta["pool_serial_until"] = map[string]any{"b": time.Now().Add(time.Minute).Format(time.RFC3339Nano)}
				if got := svc.Pick(req); got.AuthID != "b" {
					t.Fatalf("no primary rebind: %+v", got)
				}
				return
			case "disabled", "quota", "foreign":
				req.Candidates = req.Candidates[1:]
				if mode == "quota" {
					meta["pool_frozen_accounts"] = map[string]any{"a": true}
				}
				if mode == "foreign" {
					req.Candidates = req.Candidates[1:]
					if got := svc.Pick(req); got.AuthID != "" {
						t.Fatal("escaped primary")
					}
					return
				}
			case "retry":
				meta["pool_retry_source_auth"] = "a"
			default:
				busy := map[string]any{"a": true}
				meta["pool_busy_accounts"] = busy
				if mode == "stateful" || mode == "global-stateful" {
					meta["pool_portable"] = false
				}
				if mode == "global" || mode == "global-stateful" {
					req.Candidates = req.Candidates[:2]
				}
				if got := svc.Pick(req); len(got.QueueBusy) != 1 || got.QueueBusy[0] != "a" {
					t.Fatalf("lost grace: %+v", got)
				}
				meta["pool_grace_elapsed"] = true
				if mode == "full" {
					busy["b"] = true
				}
				if mode == "stateful" || mode == "global-stateful" || mode == "full" {
					if got := svc.Pick(req); len(got.QueueBusy) == 0 || got.AuthID != "" {
						t.Fatalf("unsafe switch: %+v", got)
					}
					return
				}
			}
			if got := svc.Pick(req); got.AuthID != "b" {
				t.Fatalf("no failover: %+v", got)
			}
			req.Candidates = []schedulerAuthCandidate{oauthCandidate("a", 0), oauthCandidate("b", 0)}
			req.Options.Metadata = map[string]any{metadataKeyHash: "abcd1234", "pool_portable": true}
			if got := svc.Pick(req); got.AuthID != "b" {
				t.Fatalf("binding bounced: %+v", got)
			}
		})
	}
}

func TestProtectedGreenCapacity(t *testing.T) {
	svc := newLayeredService(t, true, nil)
	svc.engine.Configure(map[string]Limit{"a": {Max: 3}})
	req := schedulerPickRequest{Provider: "codex", Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}, Options: schedulerOptions{Metadata: map[string]any{metadataKeyHash: "abcd1234", "pool_busy_accounts": map[string]any{"a": true}, "pool_active_counts": map[string]any{"a": float64(2)}}}}
	if r := svc.Pick(req); r.AuthID != "a" {
		t.Fatalf("green slot 3 unavailable: %+v", r)
	}
	req.Options.Metadata["pool_active_counts"] = map[string]any{"a": float64(3)}
	if r := svc.Pick(req); len(r.QueueBusy) != 1 {
		t.Fatalf("full account not queued: %+v", r)
	}
}

func TestRecoveryFromHostWithNoErrorCandidate(t *testing.T) {
	svc := newLayeredService(t, true, nil)
	svc.engine.Configure(map[string]Limit{"a": {Max: 4}})
	now := time.Now()
	svc.engine.SetClock(func() time.Time { return now }, nil)
	meta := map[string]any{metadataKeyHash: "abcd1234", metadataSelectedAuthID: "a", "pool_serial_until": map[string]any{"a": now.Add(10 * time.Minute).Format(time.RFC3339Nano)}}
	req := schedulerPickRequest{Provider: "codex", Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}, Options: schedulerOptions{Metadata: meta}}
	if r := svc.Pick(req); r.ExecutionLimit != 1 {
		t.Fatalf("expected serial: %+v", r)
	}
	svc.AdmitIntercept("one", nil, meta)
	if state := svc.engine.snapshots()["a"]; !state.SerialRecovery || state.ActiveCallers["abcd1234"] != 1 {
		t.Fatalf("missing recovery diagnostics: %+v", state)
	}
	meta["pool_busy_accounts"] = map[string]any{"a": true}
	meta["pool_active_counts"] = map[string]any{"a": float64(1)}
	if r := svc.Pick(req); len(r.QueueBusy) != 1 {
		t.Fatalf("ignored serial: %+v", r)
	}
	now = now.Add(10 * time.Minute)
	if r := svc.Pick(req); r.ExecutionLimit != 4 {
		t.Fatalf("capacity not restored: %+v", r)
	}
	svc.Complete("one")
}

func TestDefaultRecoveryExpiresOneMinuteAfterThaw(t *testing.T) {
	s := newLayeredService(t, true, nil)
	s.engine.Configure(map[string]Limit{"a": {Max: 4}})
	thaw := time.Now()
	now := thaw.Add(59 * time.Second)
	s.engine.SetClock(func() time.Time { return now }, nil)
	meta := map[string]any{metadataKeyHash: "abcd1234", "pool_thawed_at": map[string]any{"a": thaw.Format(time.RFC3339Nano)}}
	req := schedulerPickRequest{Provider: "codex", Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}, Options: schedulerOptions{Metadata: meta}}
	if r := s.Pick(req); r.ExecutionLimit != 1 || r.RecoveryMinutes != 1 {
		t.Fatalf("before expiry: %+v", r)
	}
	now = thaw.Add(time.Minute)
	if r := s.Pick(req); r.ExecutionLimit != 4 || s.engine.Snapshot("a").SerialRecovery {
		t.Fatalf("at expiry: %+v", r)
	}
}

func TestPoolOverridesAndSharedRecovery(t *testing.T) {
	s := newLayeredService(t, true, nil)
	raw := []byte(`{"policy":{"version":1,"provider":"codex","affinity":{"mode":"strict","recoveryMinutes":20},"pools":[{"id":"main","name":"Main","enabled":true,"affinity":{"mode":"off","recoveryMinutes":2}},{"id":"aux","name":"Aux","enabled":true}],"members":[{"poolId":"main","authId":"a","enabled":true},{"poolId":"main","authId":"b","enabled":true},{"poolId":"aux","authId":"a","enabled":true}],"bindings":[{"apiKeyHash":"abcd1234","poolId":"main"}]}}`)
	if _, err := s.Apply(raw); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	s.engine.Configure(map[string]Limit{"a": {Max: 3}, "b": {Max: 3}})
	meta := map[string]any{metadataKeyHash: "abcd1234", "pool_portable": true}
	req := schedulerPickRequest{Provider: "codex", Options: schedulerOptions{Headers: map[string][]string{"x-session-id": {"one"}}, Metadata: meta}, Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}}
	if got := s.Pick(req); got.AuthID != "a" || got.RecoveryMinutes != 20 {
		t.Fatalf("initial %+v", got)
	}
	req.Candidates = append(req.Candidates, oauthCandidate("b", 0))
	meta["pool_busy_accounts"] = map[string]any{"a": true}
	meta["pool_portable"] = false
	if got := s.Pick(req); got.AuthID != "" {
		t.Fatalf("stateful moved %+v", got)
	}
	meta["pool_portable"] = true
	if got := s.Pick(req); got.AuthID != "b" || got.RecoveryMinutes != 2 {
		t.Fatalf("off %+v", got)
	}
	stamp := time.Now().Add(-3 * time.Minute).Format(time.RFC3339Nano)
	meta["pool_thawed_at"] = map[string]any{"a": stamp, "b": stamp}
	s.Pick(req)
	if !s.engine.Snapshot("a").SerialRecovery || s.engine.Snapshot("b").SerialRecovery {
		t.Fatal("wrong shared duration")
	}
	s.engine.configureRecovery(Policy{})
	if s.engine.Snapshot("a").SerialRecovery {
		t.Fatal("failed to shorten")
	}
	s.engine.configureRecovery(Policy{Affinity: &AffinityPolicy{RecoveryMinutes: 10}})
	if !s.engine.Snapshot("b").SerialRecovery {
		t.Fatal("failed to extend")
	}
}

func TestAffinityHotPolicy(t *testing.T) {
	s := newLayeredService(t, true, nil)
	meta := map[string]any{"pool_portable": true}
	req := schedulerPickRequest{Provider: "codex", Options: schedulerOptions{Headers: map[string][]string{"x-session-id": {"one"}}, Metadata: meta}, Candidates: []schedulerAuthCandidate{oauthCandidate("a", 0)}}
	if s.Pick(req).AuthID != "a" {
		t.Fatal("initial")
	}
	if _, err := s.Apply([]byte(`{"policy":{"version":1,"provider":"codex","pools":[],"bindings":[],"members":[],"affinity":{"mode":"strict","recoveryMinutes":20}}}`)); err != nil {
		t.Fatal(err)
	}
	if err := s.Reload(); err != nil {
		t.Fatal(err)
	}
	req.Candidates = []schedulerAuthCandidate{oauthCandidate("b", 0)}
	if got := s.Pick(req); got.AuthID != "" {
		t.Fatalf("strict migrated: %+v", got)
	}
	if _, err := s.Apply([]byte(`{"policy":{"version":2,"provider":"codex","affinity":{"mode":"smart","busySeconds":5,"switchDisabled":true,"recoveryMinutes":2}}}`)); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"pool_quota_accounts", "pool_frozen_accounts", "pool_busy_accounts"} {
		meta[key] = map[string]any{"a": true}
		meta["pool_wait_ms"] = float64(4999)
		meta["pool_grace_elapsed"] = true
		if got := s.Pick(req); got.AuthID != "" {
			t.Fatalf("%s migrated: %+v", key, got)
		}
		delete(meta, key)
	}
	meta["pool_wait_ms"] = 5000
	meta["pool_busy_accounts"] = map[string]any{"a": true}
	if got := s.Pick(req); got.AuthID != "b" {
		t.Fatalf("grace: %+v", got)
	}
}
