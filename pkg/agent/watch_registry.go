package agent

import (
	"context"
	"sync"
)

// watchCancels tracks the cancel functions of live SubscribeSession watch
// streams, keyed by a per-stream token. A server shutting down cancels
// every watch here first, so GracefulStop only waits for real turns instead
// of hanging on watch streams that would otherwise run until the client
// disconnects.
var (
	watchCancelsMu sync.Mutex
	watchCancels   = make(map[uint64]context.CancelFunc)
	nextWatchID    uint64
)

// registerWatchCancel records cancel for a live watch stream and returns a
// deregistration function the handler defers.
func registerWatchCancel(cancel context.CancelFunc) func() {
	watchCancelsMu.Lock()
	nextWatchID++
	id := nextWatchID
	watchCancels[id] = cancel
	watchCancelsMu.Unlock()
	return func() {
		watchCancelsMu.Lock()
		delete(watchCancels, id)
		watchCancelsMu.Unlock()
	}
}

// CancelAllWatchStreams ends every live watch stream immediately. Turn
// streams are not registered here and are untouched.
func (s *AgentSDK) CancelAllWatchStreams() {
	watchCancelsMu.Lock()
	cancels := make([]context.CancelFunc, 0, len(watchCancels))
	for _, c := range watchCancels {
		cancels = append(cancels, c)
	}
	watchCancelsMu.Unlock()
	for _, c := range cancels {
		c()
	}
}
