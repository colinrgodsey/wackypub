package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// The generic line serves a second lock in its own ticket directory:
// a waiter on acp-session.lock does not block a session.lock caller
// and vice versa.
func TestNamedLock_SeparateLines(t *testing.T) {
	dir := t.TempDir()
	session, err := AcquireSessionLockContext(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Release()
	done := make(chan struct{})
	go func() {
		l, err := AcquireNamedLockContext(context.Background(), dir, "acp-session.lock", "acp-wait-tickets")
		if err != nil {
			t.Errorf("acp lock: %v", err)
			return
		}
		l.Release()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("acp-session.lock blocked by a session.lock holder (shared line)")
	}
	if _, err := os.Stat(filepath.Join(dir, "acp-wait-tickets")); !os.IsNotExist(err) {
		t.Fatalf("idle named-lock acquisition left ticket files: %v", err)
	}
}

// FIFO order holds on a named lock, with onWait positions.
func TestNamedLock_OrderAndPositions(t *testing.T) {
	dir := t.TempDir()
	holder, err := AcquireNamedLockContext(context.Background(), dir, "acp-session.lock", "acp-wait-tickets")
	if err != nil {
		t.Fatal(err)
	}
	positions := make([]int, 2)
	for i := range positions {
		positions[i] = -1
	}
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	// Launch waiters one at a time, waiting for each ticket to appear
	// before the next starts: arrival order is then deterministic.
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			l, err := AcquireNamedLockContext(context.Background(), dir, "acp-session.lock", "acp-wait-tickets", func(ahead int) {
				mu.Lock()
				positions[idx] = ahead
				mu.Unlock()
			})
			if err != nil {
				t.Errorf("waiter %d: %v", idx, err)
				return
			}
			mu.Lock()
			order = append(order, idx)
			mu.Unlock()
			l.Release()
		}(i)
		deadline := time.Now().Add(10 * time.Second)
		for entries, _ := os.ReadDir(filepath.Join(dir, "acp-wait-tickets")); len(entries) < i+1 && time.Now().Before(deadline); entries, _ = os.ReadDir(filepath.Join(dir, "acp-wait-tickets")) {
			time.Sleep(10 * time.Millisecond)
		}
	}
	holder.Release()
	wg.Wait()
	if len(order) != 2 || order[0] != 0 || order[1] != 1 {
		t.Fatalf("order = %v, want [0 1]", order)
	}
	if fmt.Sprint(positions) != "[0 1]" {
		t.Fatalf("positions = %v, want [0 1]", positions)
	}
}
