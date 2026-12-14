// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package halcmd

import "testing"

// setPool installs a deterministic pool state for a test, bypassing topology
// detection. `avail` is treated as both the isolated set and the free list
// (sorted descending, as InitCPUPool leaves it). The online set is a 4-CPU
// machine, so explicit-pin tests have both isolated and non-isolated CPUs.
func setPool(t *testing.T, avail []int, posixRT bool) {
	t.Helper()
	pool.mu.Lock()
	pool.online = []int{0, 1, 2, 3}
	pool.isolated = append([]int(nil), avail...)
	pool.available = append([]int(nil), avail...)
	pool.lastAssigned = -1
	pool.logger = nil
	pool.posixRT = posixRT
	pool.reserved = nil
	pool.threadCPU = nil
	pool.mu.Unlock()
}

func mustAcquire(t *testing.T, name string, cpu int) int {
	t.Helper()
	got, err := acquireCPU(name, cpu)
	if err != nil {
		t.Fatalf("acquireCPU(%q, %d) unexpected error: %v", name, cpu, err)
	}
	return got.cpu
}

// A failed creation must give back only its OWN core. Restoring a whole-pool
// snapshot taken before the acquisition would also resurrect a core handed to
// a concurrent newthread between snapshot and failure — the pool would then
// auto-assign a second thread onto a core it believes is free.
func TestReleaseCPU_UndoesOnlyOwnAcquisition(t *testing.T) {
	setPool(t, []int{3, 2}, true)

	a, err := acquireCPU("racer-a", -1)
	if err != nil {
		t.Fatalf("acquire a: %v", err)
	}
	b, err := acquireCPU("racer-b", -1)
	if err != nil {
		t.Fatalf("acquire b: %v", err)
	}
	if a.cpu != 3 || b.cpu != 2 {
		t.Fatalf("got a=%d b=%d, want 3 and 2", a.cpu, b.cpu)
	}

	// a's thread creation fails while b's succeeded.
	releaseCPU(a)

	pool.mu.Lock()
	avail := append([]int(nil), pool.available...)
	last := pool.lastAssigned
	pool.mu.Unlock()
	if len(avail) != 1 || avail[0] != 3 {
		t.Errorf("free list = %v; want [3] — b's core 2 must stay handed out", avail)
	}
	if last != 2 {
		t.Errorf("lastAssigned = %d; want 2 (b's live thread), not a's rollback", last)
	}

	// And the sequential case restores the original preference exactly.
	releaseCPU(b)
	pool.mu.Lock()
	avail = append([]int(nil), pool.available...)
	last = pool.lastAssigned
	pool.mu.Unlock()
	if len(avail) != 2 || avail[0] != 2 || avail[1] != 3 {
		t.Errorf("free list = %v; want [2 3]", avail)
	}
	if last != 3 {
		t.Errorf("lastAssigned = %d; want 3 (restored to a's still-owned value)", last)
	}
}

// The motivating case: one isolated core, base+servo. The base takes the core
// and the servo co-locates onto it instead of floating (returning -1).
func TestAcquireCPU_CoLocateSingleCore(t *testing.T) {
	setPool(t, []int{3}, true)

	if got := mustAcquire(t, "base-thread", -1); got != 3 {
		t.Fatalf("base: got cpu=%d, want 3", got)
	}
	if got := mustAcquire(t, "servo-thread", -1); got != 3 {
		t.Fatalf("servo: got cpu=%d, want 3 (co-located), not floated", got)
	}
}

// With several isolated cores, free cores are handed out fastest-first
// (descending), then overflow co-locates onto the last one assigned — leaving
// the fastest thread alone on the highest core.
func TestAcquireCPU_MultiCoreThenCoLocate(t *testing.T) {
	setPool(t, []int{3, 2}, true)

	if got := mustAcquire(t, "t1", -1); got != 3 {
		t.Fatalf("t1: got %d, want 3", got)
	}
	if got := mustAcquire(t, "t2", -1); got != 2 {
		t.Fatalf("t2: got %d, want 2", got)
	}
	if got := mustAcquire(t, "t3", -1); got != 2 {
		t.Fatalf("t3: got %d, want 2 (co-located on last assigned)", got)
	}
}

// No isolated cores at all: fall back to no affinity (-1), not a bogus core.
func TestAcquireCPU_NoIsolatedCores(t *testing.T) {
	setPool(t, nil, true)

	if got := mustAcquire(t, "servo-thread", -1); got != -1 {
		t.Fatalf("got cpu=%d, want -1 (no affinity)", got)
	}
}

// Explicit cpu=N: a free isolated core is taken; a second explicit request for
// the same core co-locates; a non-isolated (but online) core is honoured.
func TestAcquireCPU_Explicit(t *testing.T) {
	setPool(t, []int{3, 2}, true)

	if got := mustAcquire(t, "t1", 3); got != 3 {
		t.Fatalf("explicit cpu=3: got %d, want 3", got)
	}
	// 3 is now taken; requesting it again co-locates rather than erroring.
	if got := mustAcquire(t, "t2", 3); got != 3 {
		t.Fatalf("explicit cpu=3 again: got %d, want 3 (co-located)", got)
	}
	// A non-isolated CPU is a deliberate choice: honoured (with a warning).
	if got := mustAcquire(t, "t3", 0); got != 0 {
		t.Fatalf("explicit cpu=0 (online, not isolated): got %d, want 0", got)
	}
	// A CPU that is not online at all is still an error.
	if _, err := acquireCPU("t4", 9); err == nil {
		t.Fatalf("explicit cpu=9 (not online): want error, got nil")
	}
}

// Pinning to a non-isolated CPU must work on a machine with no isolcpus at all
// — the "minimal setup" of issue #265 — and must not poison auto-assignment.
func TestAcquireCPU_ExplicitNonIsolated(t *testing.T) {
	setPool(t, nil, true)

	if got := mustAcquire(t, "pinned", 1); got != 1 {
		t.Fatalf("explicit cpu=1 with no isolcpus: got %d, want 1", got)
	}
	// The pin must NOT become lastAssigned: a later auto request has no
	// isolated core to fall back to and must float, not inherit cpu=1.
	if got := mustAcquire(t, "auto", -1); got != -1 {
		t.Fatalf("auto after non-isolated pin: got %d, want -1 (no affinity)", got)
	}
}

// With isolated cores present, an explicit non-isolated pin still must not
// redirect later auto-assigned threads onto that non-isolated core.
func TestAcquireCPU_NonIsolatedPinDoesNotBecomeLastAssigned(t *testing.T) {
	setPool(t, []int{3}, true)

	if got := mustAcquire(t, "t1", -1); got != 3 {
		t.Fatalf("auto: got %d, want 3", got)
	}
	if got := mustAcquire(t, "pinned", 0); got != 0 {
		t.Fatalf("explicit cpu=0: got %d, want 0", got)
	}
	// Pool is exhausted; overflow co-locates onto the isolated core 3, not 0.
	if got := mustAcquire(t, "t2", -1); got != 3 {
		t.Fatalf("auto overflow: got %d, want 3 (isolated), not the pinned core", got)
	}
}

// Unknown topology (online never detected): an explicit pin can't be validated,
// so it is accepted rather than refused.
func TestAcquireCPU_ExplicitUnknownTopology(t *testing.T) {
	setPool(t, nil, true)
	pool.mu.Lock()
	pool.online = nil
	pool.mu.Unlock()

	if got := mustAcquire(t, "pinned", 7); got != 7 {
		t.Fatalf("explicit cpu=7 with unknown topology: got %d, want 7", got)
	}
}

// An explicit request updates lastAssigned, so a later auto (-1) request that
// finds the pool exhausted co-locates onto the explicitly-chosen core rather
// than the one the free list would have handed out.
func TestAcquireCPU_ExplicitThenAutoCoLocate(t *testing.T) {
	setPool(t, []int{3, 2}, true)

	// Explicitly take the lower core first; free list still holds 3.
	if got := mustAcquire(t, "t1", 2); got != 2 {
		t.Fatalf("explicit cpu=2: got %d, want 2", got)
	}
	// Auto pops the remaining free core (3), which becomes lastAssigned.
	if got := mustAcquire(t, "t2", -1); got != 3 {
		t.Fatalf("auto: got %d, want 3", got)
	}
	// Pool now exhausted: auto co-locates onto the last one assigned (3).
	if got := mustAcquire(t, "t3", -1); got != 3 {
		t.Fatalf("auto overflow: got %d, want 3 (co-located on last assigned)", got)
	}
}

// Reserving for the parsed newthread commands hands out the CPUs the threads
// would have taken when created in that order, and creation then uses them:
// the answer a module got before the threads existed holds.
func TestReserveThreadCPU_SameAsCreationOrder(t *testing.T) {
	setPool(t, []int{3, 2}, true)
	servo, err := ReserveThreadCPU("servo-thread", -1)
	if err != nil {
		t.Fatal(err)
	}
	base, err := ReserveThreadCPU("base-thread", -1)
	if err != nil {
		t.Fatal(err)
	}
	if servo != 3 || base != 2 {
		t.Fatalf("reserved servo=%d base=%d, want 3 and 2", servo, base)
	}
	if cpu, ok := ThreadCPU("servo-thread"); !ok || cpu != 3 {
		t.Errorf("ThreadCPU(servo-thread) before creation = %d, %v; want 3, true", cpu, ok)
	}
	if _, ok := ThreadCPU("other-thread"); ok {
		t.Error("ThreadCPU knows a thread that is neither reserved nor created")
	}

	// The creation of servo-thread takes its reservation, not a new CPU: the
	// pool is already empty, so a fresh acquisition would co-locate on 2.
	lease, ok := takeReservation("servo-thread", -1)
	if !ok || lease.cpu != 3 {
		t.Fatalf("takeReservation(servo-thread) = %+v, %v; want CPU 3", lease, ok)
	}
	recordThreadCPU("servo-thread", lease.cpu)
	if cpu, ok := ThreadCPU("servo-thread"); !ok || cpu != 3 {
		t.Errorf("ThreadCPU(servo-thread) after creation = %d, %v; want 3, true", cpu, ok)
	}
	if _, ok := takeReservation("servo-thread", -1); ok {
		t.Error("a reservation was handed out twice")
	}
	forgetThreadCPU("servo-thread")
	if _, ok := ThreadCPU("servo-thread"); ok {
		t.Error("ThreadCPU still knows a deleted thread")
	}
}

// A newthread whose cpu argument differs from the reserved one (a different
// command of the same name) does not take that reservation.
func TestTakeReservation_MatchesRequestedCPU(t *testing.T) {
	setPool(t, []int{3, 2}, true)
	if _, err := ReserveThreadCPU("servo-thread", 2); err != nil {
		t.Fatal(err)
	}
	if _, ok := takeReservation("servo-thread", -1); ok {
		t.Error("a cpu=-1 newthread took the reservation made for cpu=2")
	}
	if lease, ok := takeReservation("servo-thread", 2); !ok || lease.cpu != 2 {
		t.Errorf("takeReservation(servo-thread, 2) = %+v, %v; want CPU 2", lease, ok)
	}
}
