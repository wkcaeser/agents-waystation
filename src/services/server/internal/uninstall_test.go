package internal

import "testing"

// TestUninstallAckCorrelation covers the server-side waiter used by host
// removal: an accepted ack resolves it, unknown ids are ignored.
func TestUninstallAckCorrelation(t *testing.T) {
	server := &Server{uninstallWaiters: map[string]chan bool{}}
	waiter := make(chan bool, 1)
	server.uninstallWaiters["req-1"] = waiter
	server.signalUninstallWaiter("req-1", true)
	select {
	case accepted := <-waiter:
		if !accepted {
			t.Fatal("waiter resolved rejected")
		}
	default:
		t.Fatal("waiter was not resolved")
	}
	server.signalUninstallWaiter("missing", true)
}
