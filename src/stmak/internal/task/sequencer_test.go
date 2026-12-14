// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

// testMotion extends mockMotion with tracking for sequencer tests.
type testMotion struct {
	mockMotion
	calls     []string
	failAt    int // -1 = don't fail
	callCount int
}

func (m *testMotion) SetLine(pos Pose, vel, iniMaxvel, acc float64, motionType int32, id int32, feedUpm float64, indexerJnum int32) error {
	m.calls = append(m.calls, "SetLine")
	m.callCount++
	if m.failAt >= 0 && m.callCount > m.failAt {
		return errors.New("injected error")
	}
	return nil
}

func (m *testMotion) SpindleOn(spindle int32, speed, css_factor, css_max float64, wait int32) error {
	m.calls = append(m.calls, "SpindleOn")
	m.callCount++
	return nil
}

func (m *testMotion) SpindleOff(spindle int32) error {
	if spindle < 0 {
		// Teardown all-spindles broadcast, not queue-dispatched work.
		m.calls = append(m.calls, "SpindleOff(-1)")
	} else {
		m.calls = append(m.calls, "SpindleOff")
	}
	m.callCount++
	return nil
}

// dispatchedCalls returns the recorded calls minus the teardown SpindleOff(-1)
// broadcasts — i.e. only work dispatched from the interpreter queue, which is
// what the abort/fault tests assert on.
func (m *testMotion) dispatchedCalls() []string {
	var out []string
	for _, c := range m.calls {
		if c != "SpindleOff(-1)" {
			out = append(out, c)
		}
	}
	return out
}

// testStatus allows controlling InPosition from tests.
type testStatus struct {
	mockStatus
	inPosition atomic.Bool
}

func (s *testStatus) GetInpos() (int32, error) {
	if s.inPosition.Load() {
		return 1, nil
	}
	return 0, nil
}

func newSeqTestTask(t *testing.T) (*Task, *testMotion, *mockIO, *testStatus) {
	t.Helper()
	mot := &testMotion{failAt: -1}
	io := &mockIO{}
	stat := &testStatus{}
	stat.inPosition.Store(true) // default: in position (no waiting)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(mot, io, stat, logger)
	t.Cleanup(task.Shutdown)
	return task, mot, io, stat
}

func TestSequencer_ExecutesInOrder(t *testing.T) {
	task, mot, _, _ := newSeqTestTask(t)
	task.SetPollInterval(10 * time.Microsecond)

	task.StartSequencer()
	defer task.Shutdown()

	// Enqueue 3 linear moves
	for i := 0; i < 3; i++ {
		cmd := &LinearMoveCmd{ID: int32(i + 1)}
		if err := task.EnqueueCmd(cmd); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}

	// Close and wait for drain
	task.DrainQueue()

	if len(mot.calls) != 3 {
		t.Fatalf("expected 3 calls, got %d: %v", len(mot.calls), mot.calls)
	}
	for _, c := range mot.calls {
		if c != "SetLine" {
			t.Fatalf("expected SetLine, got %s", c)
		}
	}
}

func TestSequencer_AbortClearsQueue(t *testing.T) {
	task, mot, _, stat := newSeqTestTask(t)
	task.SetPollInterval(10 * time.Microsecond)

	// Don't be in position — force the sequencer to wait
	stat.inPosition.Store(false)

	task.StartSequencer()

	// Enqueue a command that waits for motion + more commands behind it
	for _, cmd := range []QueuedCmd{waitForMotionSingleton, &LinearMoveCmd{ID: 1}, &LinearMoveCmd{ID: 2}} {
		if err := task.EnqueueCmd(cmd); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	// The sequencer is at the wait: out of position, it stays there until the
	// abort, so seeing it once is enough.
	if !waitForCond(func() bool { return execStateIs(task, ExecWaitingForMotion) }) {
		t.Fatal("the sequencer never reached the motion wait")
	}

	// Abort via the user-facing command: it signals (AbortSequencer), joins
	// the old goroutine, and — per the aborter-owns-terminal-state contract —
	// commits ExecDone/InterpIdle itself. The raw AbortSequencer signal alone
	// deliberately leaves state untouched (the exiting sequencer writes no
	// state on abort-exit).
	if err := task.Abort(); err != nil {
		t.Fatalf("abort: %v", err)
	}

	// The motion commands after the wait should NOT have been executed
	// (the teardown's SpindleOff(-1) broadcast is not queue-dispatched work).
	if calls := mot.dispatchedCalls(); len(calls) > 0 {
		t.Fatalf("expected no motion calls after abort, got %v", calls)
	}

	// State should be reset
	task.mu.Lock()
	es := task.execState
	is := task.interpState
	task.mu.Unlock()

	if es != ExecDone {
		t.Fatalf("expected ExecDone, got %d", es)
	}
	if is != InterpIdle {
		t.Fatalf("expected InterpIdle, got %d", is)
	}
}

func TestSequencer_ErrorStopsExecution(t *testing.T) {
	task, mot, _, _ := newSeqTestTask(t)
	task.SetPollInterval(10 * time.Microsecond)

	mot.failAt = 1 // fail on 2nd call

	task.StartSequencer()
	defer task.Shutdown() // recoverSeqFault restarts the sequencer after the fault

	// Capture this generation's done channel under the lock — recoverSeqFault's
	// restart reassigns the field concurrently after the fault.
	task.mu.Lock()
	seqDone := task.seqDone
	task.mu.Unlock()

	for i := 1; i <= 3; i++ {
		if err := task.EnqueueCmd(&LinearMoveCmd{ID: int32(i)}); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}

	// Wait for sequencer to stop on error
	<-seqDone

	// Fail-fast: the mock reports an empty TP queue (depth 0 < high-water), so
	// the 2nd command's failure is a hard fault, not backpressure — the sequencer
	// surfaces it immediately WITHOUT the old ~10s / 1000x retry spin. So exactly
	// 2 motion calls run (ID 1 ok, ID 2 fails) and ID 3 is never dispatched
	// (seqFaultExit's SpindleOff(-1) broadcast is not queue-dispatched work).
	if calls := mot.dispatchedCalls(); len(calls) != 2 {
		t.Fatalf("expected exactly 2 calls (fail-fast, no retry), got %d: %v", len(calls), calls)
	}

	task.mu.Lock()
	es := task.execState
	task.mu.Unlock()

	if es != ExecError {
		t.Fatalf("expected ExecError, got %d", es)
	}
}

func TestSequencer_WaitForMotion(t *testing.T) {
	task, mot, _, stat := newSeqTestTask(t)
	task.SetPollInterval(100 * time.Microsecond)

	stat.inPosition.Store(false)

	task.StartSequencer()

	// Queue: WaitForMotion, then a linear move
	for _, cmd := range []QueuedCmd{waitForMotionSingleton, &LinearMoveCmd{ID: 1}} {
		if err := task.EnqueueCmd(cmd); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	// The sequencer reaches the wait and stays there while out of position;
	// the move queued behind it cannot have gone out. (The state is read
	// under the task lock, which orders the sequencer's writes to mot before
	// this read.)
	if !waitForCond(func() bool { return execStateIs(task, ExecWaitingForMotion) }) {
		t.Fatal("the sequencer never reached the motion wait")
	}
	if len(mot.calls) != 0 {
		t.Fatalf("expected 0 calls while waiting, got %v", mot.calls)
	}

	// Signal in-position
	stat.inPosition.Store(true)

	// Drain
	task.DrainQueue()

	if len(mot.calls) != 1 {
		t.Fatalf("expected 1 call after motion done, got %d: %v", len(mot.calls), mot.calls)
	}
}

// TestPreconditionDrainsBeforeCommand is the D7 regression: a command that
// declares Precondition()==WaitMotion is not executed until preceding motion has
// drained (replacing the canon-side syncBefore barrier). A DwellCmd (which
// declares it) queued behind a move must not run while motion is out of position.
func TestPreconditionDrainsBeforeCommand(t *testing.T) {
	// Contract: the point-acting commands declare the motion-drain precondition.
	for _, c := range []interface{ Precondition() WaitType }{
		&DwellCmd{}, &ProbeCmd{}, &RigidTapCmd{}, &SpindleOnCmd{}, &SpindleOffCmd{},
		&SpindleOrientCmd{}, &FloodOnCmd{}, &FloodOffCmd{}, &MistOnCmd{}, &MistOffCmd{},
	} {
		if c.Precondition() != WaitMotion {
			t.Errorf("%T.Precondition() = %v, want WaitMotion", c, c.Precondition())
		}
	}

	task, _, _, stat := newSeqTestTask(t)
	task.SetPollInterval(100 * time.Microsecond)
	stat.inPosition.Store(false) // motion not drained yet
	task.StartSequencer()

	// A dwell queued behind the drain must not start until motion is in position.
	if err := task.EnqueueCmd(&DwellCmd{Seconds: 0}); err != nil { // Precondition drains first
		t.Fatalf("enqueue dwell: %v", err)
	}
	// Out of position, the precondition holds the dwell at the motion wait
	// until the drain, and the state stays there. (A new task starts in
	// ExecDone, so a dwell that ran first is told apart only by never getting
	// here: the hang guard ends that case.)
	if !waitForCond(func() bool { return execStateIs(task, ExecWaitingForMotion) }) {
		t.Fatal("dwell ran before motion drained: execState never showed the motion wait")
	}
	stat.inPosition.Store(true) // motion drains → dwell proceeds
	task.DrainQueue()
}

func TestSequencer_Dwell(t *testing.T) {
	task, _, _, _ := newSeqTestTask(t)
	task.SetPollInterval(10 * time.Microsecond)

	task.StartSequencer()

	start := time.Now()
	if err := task.EnqueueCmd(&DwellCmd{Seconds: 0.01}); err != nil { // 10ms dwell
		t.Fatalf("enqueue dwell: %v", err)
	}
	task.DrainQueue()
	elapsed := time.Since(start)

	if elapsed < 8*time.Millisecond {
		t.Fatalf("dwell too short: %v", elapsed)
	}
}

func TestSequencer_MixedCommands(t *testing.T) {
	task, mot, _, _ := newSeqTestTask(t)
	task.SetPollInterval(10 * time.Microsecond)

	task.StartSequencer()

	for _, cmd := range []QueuedCmd{
		&SpindleOnCmd{Spindle: 0, Speed: 1000},
		&LinearMoveCmd{ID: 1},
		&LinearMoveCmd{ID: 2},
		&SpindleOffCmd{Spindle: 0},
	} {
		if err := task.EnqueueCmd(cmd); err != nil {
			t.Fatalf("enqueue: %v", err)
		}
	}

	task.DrainQueue()

	expected := []string{"SpindleOn", "SetLine", "SetLine", "SpindleOff"}
	if len(mot.calls) != len(expected) {
		t.Fatalf("expected %v, got %v", expected, mot.calls)
	}
	for i, e := range expected {
		if mot.calls[i] != e {
			t.Fatalf("call[%d]: expected %s, got %s", i, e, mot.calls[i])
		}
	}
}

func TestEnqueueCmd_NotRunning(t *testing.T) {
	task, _, _, _ := newSeqTestTask(t)

	err := task.EnqueueCmd(&LinearMoveCmd{ID: 1})
	if err == nil {
		t.Fatal("expected error when sequencer not running")
	}
}

// abortingStatus reports a TP queue that is still draining an abort until
// the test empties it.
type abortingStatus struct {
	mockStatus
	depth atomic.Int32
	reads atomic.Int32 // GetQueueDepth calls
}

func (m *abortingStatus) GetQueueDepth() (int32, error) {
	m.reads.Add(1)
	return m.depth.Load(), nil
}

// A motion command right after an abort used to reach the TP while it was
// still decelerating, and the TP refused it ("TP is aborting"): the move was
// dropped. The sequencer now holds motion until the abort has run out.
func TestWaitTPAbortDone_HoldsMotionUntilAbortRunsOut(t *testing.T) {
	task, _, _ := newTestTask(t)
	st := &abortingStatus{}
	st.depth.Store(3)
	task.status = st
	task.seqAbort = make(chan struct{})

	if err := task.abortMotion(); err != nil {
		t.Fatalf("abortMotion: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- task.waitTPAbortDone() }()

	// The wait has looked at the queue several times and found it busy: it
	// must still be waiting.
	if !waitForCond(func() bool { return st.reads.Load() >= 5 }) {
		t.Fatal("waitTPAbortDone never read the queue depth")
	}
	select {
	case err := <-done:
		t.Fatalf("returned (%v) while the TP still held the aborted segments", err)
	default:
	}

	st.depth.Store(0)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitTPAbortDone: %v", err)
		}
	case <-time.After(condHang):
		t.Fatal("did not return after the TP queue emptied")
	}
	if task.tpAbortPending.Load() {
		t.Fatal("abort still marked pending after it ran out")
	}

	// With no abort pending it must not wait at all, even on a busy queue.
	st.depth.Store(5)
	if err := task.waitTPAbortDone(); err != nil {
		t.Fatalf("waitTPAbortDone without a pending abort: %v", err)
	}
}

// The wait itself must give way to a sequencer abort.
func TestWaitTPAbortDone_Abortable(t *testing.T) {
	task, _, _ := newTestTask(t)
	st := &abortingStatus{}
	st.depth.Store(3)
	task.status = st
	task.seqAbort = make(chan struct{})
	_ = task.abortMotion()

	done := make(chan error, 1)
	go func() { done <- task.waitTPAbortDone() }()
	close(task.seqAbort)
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("got %v, want context.Canceled", err)
		}
	case <-time.After(condHang):
		t.Fatal("did not give way to the sequencer abort")
	}
}
