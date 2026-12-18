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
