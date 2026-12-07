package himalaya

import (
	"testing"
	"time"
)

func TestOperationTimeoutMovesOnlyWithinTheConfiguredRange(t *testing.T) {
	client := &Client{}
	client.timeout.Store(int64(time.Second))
	client.SetOperationTimeout(3 * time.Second)
	if client.operationTimeout() != 3*time.Second {
		t.Fatalf("raised = %v", client.operationTimeout())
	}
	for _, invalid := range []time.Duration{0, -time.Second, maximumOperationTimeout + time.Millisecond} {
		client.SetOperationTimeout(invalid)
		if client.operationTimeout() != 3*time.Second {
			t.Fatalf("accepted %v", invalid)
		}
	}
	client.SetOperationTimeout(time.Second)
	if client.operationTimeout() != time.Second {
		t.Fatalf("lowered = %v", client.operationTimeout())
	}
	var missing *Client
	missing.SetOperationTimeout(time.Second) // A nil session ignores the bound.
}
