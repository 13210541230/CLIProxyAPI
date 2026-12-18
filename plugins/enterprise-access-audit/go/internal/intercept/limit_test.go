package intercept

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/model"
	"github.com/router-for-me/CLIProxyAPI/v8/plugins/enterprise-access-audit/go/internal/store"
)

func TestKeyLimitFIFO(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var g KeyLimiter
		l := model.Limit{Mode: "custom", Seconds: 1, Successes: 1, Concurrent: 1, Wait: 5, Queue: 3}
		ctx := context.Background()
		for _, k := range []string{"a", "a", "b"} {
			if code := g.acquire(ctx, k, k, l); code != "" {
				t.Fatal(code)
			}
		}
		results := make(chan string, 10)
		for i := 0; i < 9; i++ {
			id := fmt.Sprint(i)
			go func() { results <- id + g.acquire(ctx, "a", id, l) }()
			synctest.Wait()
			if i >= 3 {
				if got := <-results; got != id+"client_key_queue_full" {
					t.Fatal(got)
				}
				g.finish(id, false)
			}
		}
		if len(results) != 0 {
			t.Fatal("over-admission")
		}
		g.finish("a", true)
		if got := <-results; got != "0" {
			t.Fatal(got)
		}
		if a := g.finish("0", false); a.WaitMS != 1000 || a.Counted {
			t.Fatal(a)
		}
		if got := <-results; got != "1" {
			t.Fatal(got)
		}
		if got := <-results; got != "2client_key_queue_timeout" {
			t.Fatal(got)
		}
		g.finish("1", true)
		if got := g.acquire(ctx, "a", "long", l); got != "" {
			t.Fatal(got)
		}
	})
}

func TestKeyLimitCompletion(t *testing.T) {
	for _, audit := range []bool{false, true} {
		h, m := newTestHandlerWithAudit(t, audit)
		ctx := context.Background()
		limit := model.Limit{Mode: "custom", Seconds: 60, Successes: 1, Concurrent: 1}
		if err := m.WithStore(ctx, func(s *store.Store) error { return s.UpdateSettings(ctx, store.SettingsPatch{Limit: &limit}) }); err != nil {
			t.Fatal(err)
		}
		req := Request{SourceFormat: "openai-response", Stream: true, Body: []byte(`{"input":"test"}`), Metadata: map[string]any{KeyHashMetadataKey: "12345678", RequestPathMetadataKey: "/v1/responses", "caller_scope": "scope-a"}}
		for _, outcome := range []string{"failed", "canceled", "succeeded", "rejected"} {
			req.RequestID = outcome
			got, err := h.Intercept(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if outcome == "rejected" {
				if !got.Terminate || got.StatusCode != 429 || got.ResponseHeaders.Get("Retry-After") != "5" {
					t.Fatalf("rejection: %+v", got)
				}
			} else if got.Terminate {
				t.Fatal(outcome)
			}
			if err := h.Complete(ctx, Completion{RequestID: req.RequestID, SourceFormat: req.SourceFormat, Metadata: req.Metadata, Outcome: outcome, StatusCode: 200}); err != nil {
				t.Fatal(err)
			}
		}
		if audit {
			if err := m.WithStore(ctx, func(s *store.Store) error {
				row, err := s.GetAuditByRequestID(ctx, "rejected")
				if err == nil && (row.Limit == nil || row.ErrorCode != "client_key_rate_limited" || row.RetryAfterSeconds != 5) {
					t.Errorf("audit: %+v", row)
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
}
