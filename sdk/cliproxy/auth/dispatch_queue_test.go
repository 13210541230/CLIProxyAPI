package auth

import (
	"context"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	"testing"
	"testing/synctest"
	"time"
)

func TestDispatchFairness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &Manager{}
		release := m.reserveExecution("a")
		got := make(chan int, 5)
		run := func(ctx context.Context, n int, id string, key string) {
			go func() {
				err := m.dispatch.wait(ctx, key, func() (*busyPick, error) {
					r := m.reserveExecution(id)
					if r == nil {
						return &busyPick{pluginapi.SchedulerPickResponse{QueuePool: "main", QueueBusy: []string{id}, QueueKeyMax: 2}}, nil
					}
					got <- n
					r()
					return nil, nil
				})
				if err != nil {
					if ctx.Err() == nil && SafeResponseHeaders(err).Get("Retry-After") != "5" {
						t.Errorf("unexpected rejection %v", err)
					}
					got <- -n
				}
			}()
			synctest.Wait()
		}
		ctx := context.Background()
		cancelCtx, cancel := context.WithCancel(ctx)
		run(ctx, 1, "a", "k")
		run(cancelCtx, 2, "a", "k")
		run(ctx, 3, "a", "k")
		run(ctx, 4, "b", "k2")
		cancel()
		synctest.Wait()
		run(ctx, 5, "a", "k")
		release()
		synctest.Wait()
		for _, n := range []int{-3, 4, -2, 1, 5} {
			if v := <-got; v != n {
				t.Fatalf("got %v want %v", v, n)
			}
		}
		if len(m.dispatch.tickets) != 0 {
			t.Fatal("orphaned ticket")
		}
	})
}
func TestDispatchTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &dispatchQueue{}
		start := time.Now()
		err := q.wait(context.Background(), "k", func() (*busyPick, error) {
			return &busyPick{pluginapi.SchedulerPickResponse{QueueBusy: []string{"a"}}}, nil
		})
		if time.Since(start) != 30*time.Second || !isRequestStopError(err) || statusCodeFromError(unwrapExecutionBoundaryError(err)) != 429 || SafeResponseHeaders(unwrapExecutionBoundaryError(err)).Get("Retry-After") != "5" {
			t.Fatalf("timeout: %v after %v", err, time.Since(start))
		}
	})
}

func TestSerialAfterFreezeAndParallelRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := NewManager(nil, nil, nil)
		m.auths["red"] = &Auth{ID: "red", Provider: "codex"}
		red := m.auths["red"]
		m.freezeRateLimitedAccount(red, time.Now().Add(30*time.Second))
		if m.accountFreezeBeforeDispatch(red, "m") == nil {
			t.Fatal("frozen auth admitted")
		}
		time.Sleep(30 * time.Second)
		if m.accountFreezeBeforeDispatch(red, "m") != nil {
			t.Fatal("freeze did not expire")
		}
		first := m.reserveSlots("red", 5)
		if first == nil || m.reserveSlots("red", 5) != nil {
			t.Fatal("recovered account allowed overlap")
		}
		green := m.reserveSlots("green", 5)
		other := m.reserveSlots("green", 5)
		if green == nil || other == nil {
			t.Fatal("green account serialized")
		}
		green()
		other()
		acquired := make(chan func(), 1)
		go func() {
			err := m.dispatch.wait(context.Background(), "1234abcd", func() (*busyPick, error) {
				if release := m.reserveSlots("red", 5); release != nil {
					acquired <- release
					return nil, nil
				}
				return &busyPick{pluginapi.SchedulerPickResponse{QueueBusy: []string{"red"}}}, nil
			})
			if err != nil {
				t.Error(err)
			}
		}()
		synctest.Wait()
		if len(acquired) != 0 || m.DispatchLoad("red")["queue_callers"].(map[string]int)["1234abcd"] != 1 {
			t.Fatal("second request did not wait")
		}
		first()
		synctest.Wait()
		if len(acquired) != 1 {
			t.Fatal("queue stalled")
		}
		(<-acquired)()
		time.Sleep(59 * time.Second)
		slot := m.reserveSlots("red", 5)
		if slot == nil || m.reserveSlots("red", 5) != nil {
			t.Fatal("serial recovery ended early")
		}
		slot()
		time.Sleep(time.Second)
		r := m.reserveSlots("red", 5)
		s := m.reserveSlots("red", 5)
		if r == nil || s == nil {
			t.Fatal("capacity not restored")
		}
		r()
		s()
	})
}
