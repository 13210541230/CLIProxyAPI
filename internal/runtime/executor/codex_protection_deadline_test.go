package executor

import (
	"testing"
	"time"
)

func TestCodexEmbeddedOverloadDeadline(t *testing.T) {
	event := []byte(`{"type":"response.failed","response":{"error":{"code":"server_is_overloaded","headers":{"retry-after-ms":"9000"}}}}`)
	err, body, ok := codexTerminalFailureErr(event)
	if !ok {
		t.Fatal("expected terminal failure")
	}
	for _, e := range []statusErr{err, newCodexBootstrapOverloadErr(body)} {
		if d := e.RetryAfter(); d == nil || *d != 9*time.Second {
			t.Fatalf("unexpected deadline: %v", d)
		}
	}
}
