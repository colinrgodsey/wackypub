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

// writeLeftoverTicket drops a ticket file by hand (unlocked) as if its
// owner died before taking the line.
func writeLeftoverTicket(t *testing.T, agentDir, name string, content []byte) string {
	t.Helper()
	dir := filepath.Join(agentDir, waitTicketsDirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestWaitTicket_LeftoverWithLivingPIDPasses(t *testing.T) {
	agentDir := t.TempDir()
	// A leftover ticket naming a living process (e.g. a reused PID after
	// a reboot): liveness is decided by the lock, not the number.
	writeLeftoverTicket(t, agentDir, "01798760000000000001-1-living.ticket", []byte("1\n"))
	l, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatalf("leftover ticket blocked the lock: %v", err)
	}
	l.Release()
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("%d leftover ticket files remain", n)
	}
}

func TestWaitTicket_EmptyTicketPasses(t *testing.T) {
	agentDir := t.TempDir()
	// Empty: the owner was killed between creating the file and locking it.
	writeLeftoverTicket(t, agentDir, "01798760000000000002-42-empty.ticket", nil)
	l, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatalf("empty ticket blocked the lock: %v", err)
	}
	l.Release()
	if n := waitTicketsPresent(t, agentDir); n != 0 {
		t.Fatalf("%d empty ticket files remain", n)
	}
}

func TestWaitTicket_NewcomerDoesNotJumpLine(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	acquire := func(name string, wg *sync.WaitGroup) {
		defer wg.Done()
		l, err := AcquireSessionLockContext(context.Background(), agentDir)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return
		}
		mu.Lock()
		order = append(order, name)
		mu.Unlock()
		l.Release()
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go acquire("waiter", &wg)
	// Ensure the waiter has taken its ticket before releasing.
	deadline := time.Now().Add(10 * time.Second)
	for waitTicketsPresent(t, agentDir) < 1 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if waitTicketsPresent(t, agentDir) < 1 {
		t.Fatal("waiter never took a ticket")
	}
	holder.Release()
	go acquire("newcomer", &wg)
	wg.Wait()
	if len(order) != 2 || order[0] != "waiter" || order[1] != "newcomer" {
		t.Fatalf("order = %v, want [waiter newcomer]", order)
	}
}

// Concurrent arrivals: every waiter gets exactly one position in range,
// and the head of the line reports 0. Exact per-waiter positions under
// truly concurrent arrivals are not guaranteed (a waiter can count
// before an earlier arrival's rename lands); the gated sequential test
// covers exact positions.
func TestWaitTicket_PositionAcrossWaiters(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	positions := make([]int, 3)
	for i := range positions {
		positions[i] = -1
	}
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			var got []int
			l, err := AcquireSessionLockContext(context.Background(), agentDir, func(ahead int) {
				got = append(got, ahead)
			})
			if err != nil {
				t.Errorf("waiter: %v", err)
				return
			}
			if len(got) != 1 {
				t.Errorf("waiter %d: onWait fired %d times, want 1", idx, len(got))
			}
			positions[idx] = got[0]
			l.Release()
		}(i)
	}
	deadline := time.Now().Add(10 * time.Second)
	for waitTicketsPresent(t, agentDir) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if waitTicketsPresent(t, agentDir) < 3 {
		t.Fatal("waiters never took tickets")
	}
	holder.Release()
	wg.Wait()
	zeroSeen := false
	for _, pos := range positions {
		if pos < 0 || pos > 2 {
			t.Fatalf("position %d out of range in %v", pos, positions)
		}
		if pos == 0 {
			zeroSeen = true
		}
	}
	if !zeroSeen {
		t.Fatalf("no waiter reported position 0: %v", positions)
	}
}

func TestWaitTicket_TempFilesIgnored(t *testing.T) {
	agentDir := t.TempDir()
	dir := filepath.Join(agentDir, waitTicketsDirName)
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	// An unlocked temporary file (the old .tmp-<name>.ticket form and the
	// new .tmp-<pid>-<rand> form) must never be treated as a ticket.
	tmpOld := filepath.Join(dir, ".tmp-01798760000000000001-1-abcdef01.ticket")
	tmpNew := filepath.Join(dir, ".tmp-1-abcdef01")
	for _, f := range []string{tmpOld, tmpNew} {
		if err := os.WriteFile(f, nil, 0644); err != nil {
			t.Fatal(err)
		}
	}
	if _, blocked := lineBlocked(agentDir, waitTicketsDirName, ""); blocked {
		t.Fatal("temp files block the line")
	}
	for _, f := range []string{tmpOld, tmpNew} {
		if _, err := os.Stat(f); err != nil {
			t.Fatalf("temp file %s was removed by the line scan: %v", f, err)
		}
	}
	l, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatalf("temp files blocked acquisition: %v", err)
	}
	l.Release()
}

func TestWaitTicket_SequentialArrivalExactPositions(t *testing.T) {
	agentDir := t.TempDir()
	holder, err := AcquireSessionLockContext(context.Background(), agentDir)
	if err != nil {
		t.Fatal(err)
	}
	positions := make([]int, 3)
	for i := range positions {
		positions[i] = -1
	}
	var wg sync.WaitGroup
	// Launch waiters one at a time, waiting for each ticket to appear
	// before the next starts: arrival order is then deterministic.
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			l, err := AcquireSessionLockContext(context.Background(), agentDir, func(ahead int) {
				positions[idx] = ahead
			})
			if err != nil {
				t.Errorf("waiter: %v", err)
				return
			}
			l.Release()
		}(i)
		deadline := time.Now().Add(10 * time.Second)
		for waitTicketsPresent(t, agentDir) < i+1 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if waitTicketsPresent(t, agentDir) < i+1 {
			t.Fatalf("waiter %d never took a ticket", i)
		}
	}
	holder.Release()
	wg.Wait()
	if fmt.Sprint(positions) != "[0 1 2]" {
		t.Fatalf("positions = %v, want [0 1 2] in arrival order", positions)
	}
}
