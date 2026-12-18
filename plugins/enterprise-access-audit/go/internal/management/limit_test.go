package management

import (
	"context"
	"net/http"
	"testing"
)

func TestClientLimitSettingsAndOverride(t *testing.T) {
	h, _ := newTestHandler(t)
	put := func(path, body string, expected int) {
		t.Helper()
		r := h.Handle(context.Background(), ManagementRequest{Method: http.MethodPut, Path: path, Body: []byte(body)})
		if r.StatusCode != expected {
			t.Fatalf("%s: %d %s", path, r.StatusCode, r.Body)
		}
	}
	put(SettingsPath, `{"client_limit":{"mode":"custom","seconds":1,"successes":1,"concurrent":1,"wait":5,"queue":3}}`, 200)
	put(SettingsPath, `{"client_limit":{"mode":"custom","seconds":0}}`, 400)
	put(SettingsPath, `{"audit_enabled":false}`, 200)
	var settings settingsResponse
	decodeResponse(t, h.getSettings(context.Background()), &settings)
	if settings.Limit.Successes != 1 || settings.Limit.Wait != 5 || settings.Limit.Queue != 3 {
		t.Fatal(settings)
	}
	put(BatchPoliciesPath, `{"key_hashes":["abcdef12","abcd1234"],"denied_models":["a"]}`, 200)
	put(BatchPoliciesPath, `{"key_hashes":["abcdef12","abcd1234"],"limit_key_hash":"abcdef12","client_limit":{"mode":"off"}}`, 200)
	put(PolicyPath, `{"key_hash":"abcdef12","audit_enabled":false}`, 200)
	var data struct {
		Policies []policyResponse `json:"policies"`
	}
	decodeResponse(t, h.listPolicies(context.Background(), nil), &data)
	if len(data.Policies) != 2 || data.Policies[0].Limit.Mode != "" || data.Policies[1].Limit.Mode != "off" || len(data.Policies[1].DeniedModels) != 1 {
		t.Fatalf("%+v", data)
	}
}
