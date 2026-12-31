package agent

import "context"

// registerWatchCancel records cancel for a live watch stream and returns a
// deregistration function the handler defers. When shutdown has already
// begun, the stream is cancelled immediately so a late-registered watch
// cannot hold GracefulStop open.
func (s *AgentSDK) registerWatchCancel(cancel context.CancelFunc) func() {
	s.watchMu.Lock()
	if s.watchShutdown {
		s.watchMu.Unlock()
		cancel()
		return func() {}
	}
	if s.watchCancels == nil {
		s.watchCancels = make(map[uint64]context.CancelFunc)
	}
	s.nextWatchID++
	id := s.nextWatchID
	s.watchCancels[id] = cancel
	s.watchMu.Unlock()
	return func() {
		s.watchMu.Lock()
		delete(s.watchCancels, id)
		s.watchMu.Unlock()
	}
}

// CancelAllWatchStreams ends every live watch stream immediately and makes
// shutdown sticky: any watch registering afterwards is cancelled at once.
// Turn streams are not registered here and are untouched.
func (s *AgentSDK) CancelAllWatchStreams() {
	s.watchMu.Lock()
	s.watchShutdown = true
	cancels := make([]context.CancelFunc, 0, len(s.watchCancels))
	for _, c := range s.watchCancels {
		cancels = append(cancels, c)
	}
	s.watchMu.Unlock()
	for _, c := range cancels {
		c()
	}
}
