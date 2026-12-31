package agent

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestWaitTicketHelper is not a test: when re-executed with the env flag
// it waits for the session lock in agentDir (as a separate process) and
// reports when it has taken a ticket.
func TestWaitTicketHelper(t *testing.T) {
	if os.Getenv("WACKYPUB_TEST_WAIT_TICKET_HELPER") != "1" {
		t.Skip("helper subprocess only")
	}
	agentDir := os.Getenv("WACKYPUB_TEST_WAIT_TICKET_DIR")
	if _, err := os.Stat(filepath.Join(agentDir, "waiting")); err != nil {
		_ = os.WriteFile(filepath.Join(agentDir, "waiting"), []byte("1"), 0644)
	}
	if _, err := AcquireSessionLockContext(context.Background(), agentDir); err != nil {
		t.Fatalf("helper lock: %v", err)
	}
	_ = os.WriteFile(filepath.Join(agentDir, "acquired"), []byte("1"), 0644)
	select {}
}

func waitTicketsPresent(t *testing.T, agentDir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(agentDir, waitTicketsDirName))
	if err != nil {
		return 0
	}
	n := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ticket") {
			n++
		}
	}
	return n
}

func TestWaitTicket_IdleLeavesNoFiles(t *testing.T) {
	agentDir := t.TempDir()
	lock, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	lock.Release()
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("idle acquire left %d ticket files", n)
	}
}

func TestWaitTicket_Order(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			time.Sleep(time.Duration(n*60) * time.Millisecond)
			l, err := AcquireSessionLockContext(context.Background(), agentDir)
			if err != nil {
				t.Errorf("waiter %d: %v", n, err)
				return
			}
			mu.Lock()
			order = append(order, n)
			mu.Unlock()
			l.Release()
		}(i)
	}
	// Give the waiters time to take tickets in order.
	time.Sleep(400 * time.Millisecond)
	holder.Release()
	wg.Wait()
	if fmt.Sprint(order) != "[0 1 2 3]" {
		t.Fatalf("acquisition order = %v, want [0 1 2 3]", order)
	}
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("%d ticket files left after the line drained", n)
	}
}

func TestWaitTicket_KilledWaiterPasses(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestWaitTicketHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WACKYPUB_TEST_WAIT_TICKET_HELPER=1", "WACKYPUB_TEST_WAIT_TICKET_DIR="+agentDir)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for waitTicketsPresent(t, agentDir) < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if waitTicketsPresent(t, agentDir) < 1 {
		t.Fatal("helper never took a ticket")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	// The dead waiter's ticket must not block the line.
	done := make(chan error, 1)
	go func() {
		l, err := AcquireSessionLockContext(context.Background(), agentDir)
		if err == nil {
			l.Release()
		}
		done <- err
	}()
	holder.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("next waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("next waiter blocked behind a dead ticket")
	}
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("%d ticket files left", n)
	}
}

func TestWaitTicket_CancelledWaiterLeavesNoTicket(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Release()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := AcquireSessionLockContext(ctx, agentDir)
		errCh <- err
	}()
	deadline := time.Now().Add(10 * time.Second)
	for waitTicketsPresent(t, agentDir) < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("cancelled waiter should error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("cancelled waiter did not return")
	}
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("cancelled waiter left %d ticket files", n)
	}
}

func TestWaitTicket_OldBinaryInBetween(t *testing.T) {
	agentDir := t.TempDir()
	// An old binary holding the lock with a raw flock (no ticket).
	f, err := os.OpenFile(filepath.Join(agentDir, "session.lock"), os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		l, err := AcquireSessionLockContext(context.Background(), agentDir)
		if err == nil {
			l.Release()
		}
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	f.Close()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waiter behind old binary: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("waiter behind old binary never acquired")
	}
}

func TestWaitTicket_TicketFailureFallsBack(t *testing.T) {
	agentDir := t.TempDir()
	// Make the ticket directory unusable: a regular file in its place.
	if err := os.WriteFile(filepath.Join(agentDir, waitTicketsDirName), []byte("not a dir"), 0644); err != nil {
		t.Fatal(err)
	}
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		l, err := AcquireSessionLockContext(context.Background(), agentDir)
		if err == nil {
			l.Release()
		}
		done <- err
	}()
	time.Sleep(300 * time.Millisecond)
	holder.Release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("fallback waiter: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("fallback waiter never acquired")
	}
}
