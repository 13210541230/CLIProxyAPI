package auth

import (
	"context"
	"testing"
	"time"
)

func TestCodexReenableAvailability(t *testing.T) {
	now := time.Now()
	until := now.Add(time.Hour)
	for _, tc := range []struct {
		name    string
		change  func(*Auth)
		blocked bool
	}{
		{"orphan", func(a *Auth) {}, false},
		{"cooldown", func(a *Auth) { a.NextRetryAfter = until }, true},
		{"quota", func(a *Auth) { a.Quota = QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: until} }, true},
		{"model", func(a *Auth) { a.ModelStates = map[string]*ModelState{"m": {Unavailable: true, NextRetryAfter: until}} }, true},
		{"unauthorized", func(a *Auth) { a.LastError = &Error{HTTPStatus: 401} }, true},
		{"signin", func(a *Auth) { a.RequiresSignIn = true }, true},
		{"expired", func(a *Auth) { a.Metadata["expired"] = now.Add(-time.Hour).Format(time.RFC3339) }, true},
		{"other", func(a *Auth) { a.Provider = "claude" }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &Auth{ID: "a", Provider: "codex", Status: StatusActive, Unavailable: true, Metadata: map[string]any{"auth_kind": "oauth", "access_token": "test", "expired": until.Format(time.RFC3339)}}
			tc.change(a)
			blocked, _, _ := isAuthBlockedForModel(a, "m", now)
			if blocked != tc.blocked {
				t.Errorf("selection blocked=%v", blocked)
			}
			if tc.name == "other" {
				return
			}
			m := NewManager(nil, nil, nil)
			ctx := context.Background()
			if _, err := m.Register(ctx, a); err != nil {
				t.Fatal(err)
			}
			for _, disabled := range []bool{true, false} {
				_, ok, err := m.Modify(ctx, "a", 0, func(current *Auth) error {
					if tc.name == "orphan" && disabled {
						current.Unavailable = true
					}
					current.Disabled = disabled
					current.Status = StatusActive
					if disabled {
						current.Status = StatusDisabled
					}
					return nil
				})
				if err != nil || !ok {
					t.Fatalf("modify: %v", err)
				}
			}
			got, _ := m.GetByID("a")
			blocked, _, _ = isAuthBlockedForModel(got, "m", now)
			if blocked != tc.blocked || !tc.blocked && got.Unavailable {
				t.Errorf("after toggle blocked=%v unavailable=%v", blocked, got.Unavailable)
			}
		})
	}
}
