// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motstat"
)

// orientStatus reports a fixed OrientState for spindle 0 (1 = in progress,
// 0 = complete/idle, 2 = fault), so waitSpindleOriented can be driven directly.
type orientStatus struct {
	mockStatus
	orientState int32
	reads       atomic.Int32 // GetStatus calls
}

func (s *orientStatus) GetStatus() (motstat.MotionStatus, error) {
	s.reads.Add(1)
	var ms motstat.MotionStatus
	ms.Spindles[0].OrientState = s.orientState
	return ms, nil
}

func newOrientTask(t *testing.T, orientState int32) *Task {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(&testMotion{failAt: -1}, &mockIO{}, &orientStatus{orientState: orientState}, logger)
	t.Cleanup(task.Shutdown)
	task.seqAbort = make(chan struct{}) // never closed: exercises the timeout/complete paths, not abort
	return task
}

// orientStatusOf is the fake status newOrientTask installed.
func orientStatusOf(task *Task) *orientStatus { return task.status.(*orientStatus) }

// A spindle stuck IN_PROGRESS must fault the wait once the M19 timeout elapses,
// not hang the run forever. Regression guard for the dropped orient timeout.
func TestWaitSpindleOriented_Timeout(t *testing.T) {
	task := newOrientTask(t, 1) // OrientState=1: never completes
	task.SetPollInterval(1 * time.Millisecond)

	start := time.Now()
	err := task.waitSpindleOriented(0.03) // 30ms timeout
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("expected a timeout error from a stuck orient, got nil (would hang the run)")
	}
	// The timeout is wall time. A load can only lengthen the wait, so the
	// lower bound is exact; the upper one is an order of magnitude, there to
	// catch a unit error (seconds taken as milliseconds is 1000x), not to
	// time the wake-up.
	if elapsed < 30*time.Millisecond {
		t.Errorf("orient wait gave up after %v, before its 30 ms timeout", elapsed)
	}
	if elapsed > 10*time.Second {
		t.Errorf("orient wait returned after %v for a 30 ms timeout: the timeout is not in seconds", elapsed)
	}
	// The helper must NOT commit the terminal fault state itself: seqFaultExit
	// in the sequencer owns that, atomically with the mdiQueue flush (D3). A
	// direct-driven wait therefore leaves execState non-terminal.
	task.mu.Lock()
	es := task.execState
	task.mu.Unlock()
	if es == ExecError {
		t.Errorf("execState = ExecError: the wait helper committed the terminal state itself; that is seqFaultExit's job (D3)")
	}
}

// The timeout must not disturb the normal completion path: an already-oriented
// spindle returns cleanly, well within the timeout.
func TestWaitSpindleOriented_CompletesBeforeTimeout(t *testing.T) {
	task := newOrientTask(t, 0) // OrientState=0: complete
	task.SetPollInterval(1 * time.Millisecond)

	if err := task.waitSpindleOriented(10.0); err != nil {
		t.Fatalf("expected clean completion, got %v", err)
	}
	task.mu.Lock()
	es := task.execState
	task.mu.Unlock()
	if es != ExecDone {
		t.Errorf("execState = %v, want ExecDone", es)
	}
}

// A non-positive timeout keeps the legacy wait-indefinitely behavior; abort
// still ends it. (Confirms the nil-timer select case never fires spuriously.)
func TestWaitSpindleOriented_ZeroTimeoutWaitsThenAborts(t *testing.T) {
	task := newOrientTask(t, 1) // stuck in progress
	task.SetPollInterval(1 * time.Millisecond)

	done := make(chan error, 1)
	go func() { done <- task.waitSpindleOriented(0) }()

	// With no timeout it must still be waiting after it has seen the orient
	// in progress several times...
	st := orientStatusOf(task)
	if !waitForCond(func() bool { return st.reads.Load() >= 5 }) {
		t.Fatal("the orient wait never read the status")
	}
	select {
	case err := <-done:
		t.Fatalf("expected indefinite wait with timeout=0, returned early: %v", err)
	default:
	}
	// ...and abort must end it.
	close(task.seqAbort)
	select {
	case <-done:
	case <-time.After(condHang):
		t.Fatal("abort did not end the indefinite orient wait")
	}
}
