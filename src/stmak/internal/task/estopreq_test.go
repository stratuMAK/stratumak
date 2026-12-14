// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"slices"
	"sync"
	"testing"
)

// relayIO wires user-enable-out to emc-enable-in. With loop set the pin follows
// a request at once (a HAL loopback); without it the test moves the pin itself,
// as a relay or latch between the two would, late. The one-shot hooks stop a
// call at a chosen point so a test can force one interleaving.
type relayIO struct {
	*mockIOWithStatus
	loop bool

	hmu       sync.Mutex
	requests  []string // "estop" / "estop-off", in the order they reached the pin
	ioAborts  []int32
	onEstopOn func() // runs inside EstopOn, after the pin moved
	onStatus  func() // runs inside GetIOFullStatus, after the sample was taken
}

func newRelayIO(loop bool) *relayIO {
	r := &relayIO{mockIOWithStatus: &mockIOWithStatus{}, loop: loop}
	r.status = IOStatusDone
	r.estop = true // iocontrol starts with user-enable-out low
	return r
}

// install makes r the task's IO controller and status reader.
func (r *relayIO) install(task *Task) {
	task.io = r
	task.SetIOStatusReader(r)
}

func (r *relayIO) take(hook *func()) func() {
	r.hmu.Lock()
	defer r.hmu.Unlock()
	f := *hook
	*hook = nil
	return f
}

func (r *relayIO) arm(hook *func(), f func()) {
	r.hmu.Lock()
	*hook = f
	r.hmu.Unlock()
}

func (r *relayIO) request(s string, estop bool) {
	r.hmu.Lock()
	r.requests = append(r.requests, s)
	r.hmu.Unlock()
	if r.loop {
		r.setEstop(estop)
	}
}

func (r *relayIO) EstopOn() error {
	r.request("estop", true)
	if f := r.take(&r.onEstopOn); f != nil {
		f()
	}
	return nil
}

func (r *relayIO) EstopOff() error {
	r.request("estop-off", false)
	return nil
}

func (r *relayIO) IoAbort(reason int32) error {
	r.hmu.Lock()
	r.ioAborts = append(r.ioAborts, reason)
	r.hmu.Unlock()
	return nil
}

func (r *relayIO) GetIOFullStatus() (IOFullStatus, error) {
	st, err := r.mockIOWithStatus.GetIOFullStatus()
	if f := r.take(&r.onStatus); f != nil {
		f()
	}
	return st, err
}

func (r *relayIO) lastRequest() string {
	r.hmu.Lock()
	defer r.hmu.Unlock()
	if len(r.requests) == 0 {
		return ""
	}
	return r.requests[len(r.requests)-1]
}

func (r *relayIO) aborts() []int32 {
	r.hmu.Lock()
	defer r.hmu.Unlock()
	return slices.Clone(r.ioAborts)
}

func stateOf(task *Task) TaskState {
	task.mu.Lock()
	defer task.mu.Unlock()
	return task.state
}

// TestEstop_CommandedNotTakenForExternal: with user-enable-out looped to
// emc-enable-in, emc-enable-in reads estop the moment the commanded estop
// request is out, while the state still says On. A monitor pass in that gap
// must leave the estop to the command: taken for an external one it reported
// "External E-Stop asserted", aborted with the aux-estop reason, and left
// setState the light teardown of a machine already down.
func TestEstop_CommandedNotTakenForExternal(t *testing.T) {
	task, _, _, _, ep := newMonitorTestTask(t)
	rio := newRelayIO(true)
	rio.install(task)
	bringUp(t, task)
	task.StartSequencer()
	mon := newMonitor(task, nil, nil, rio)
	rio.hmu.Lock()
	rio.ioAborts = nil // bring-up's estop reset aborted too
	rio.hmu.Unlock()

	inEstopOn := make(chan struct{})
	release := make(chan struct{})
	rio.arm(&rio.onEstopOn, func() {
		close(inEstopOn)
		<-release
	})
	setDone := make(chan error, 1)
	go func() { setDone <- task.SetState(int32(StateEstop)) }()
	<-inEstopOn // the pin is low, the state still On

	// The monitor pass either completes without acting on the pin, or acts
	// on it (it samples it) and then needs cmdMu, which the stopped command
	// holds -- so wait for whichever comes first, then let the command go on.
	sampled := make(chan struct{})
	rio.arm(&rio.onStatus, func() { close(sampled) })
	monDone := make(chan struct{})
	go func() {
		mon.checkEstop()
		close(monDone)
	}()
	select {
	case <-monDone:
	case <-sampled:
	}
	close(release)
	if err := <-setDone; err != nil {
		t.Fatalf("SetState(Estop): %v", err)
	}
	<-monDone

	if st := stateOf(task); st != StateEstop {
		t.Fatalf("state = %s after the commanded estop, want estop", st)
	}
	if errs := ep.getErrors(); slices.Contains(errs, "External E-Stop asserted") {
		t.Errorf("a commanded estop was reported as external: operator errors %v", errs)
	}
	if got, want := rio.aborts(), []int32{emcAbortTaskStateEstop}; !slices.Equal(got, want) {
		t.Errorf("IO abort reasons = %v, want %v (one abort, the commanded estop's full teardown)", got, want)
	}
}

// TestEstop_SampleBeforeRequestDiscarded: a monitor sample of emc-enable-in
// taken before a commanded estop's request (still high), applied after the
// command committed Estop, read as an estop already cleared and turned the
// state into estop-reset with user-enable-out low.
func TestEstop_SampleBeforeRequestDiscarded(t *testing.T) {
	task, _, _, _, _ := newMonitorTestTask(t)
	rio := newRelayIO(true)
	rio.install(task)
	bringUp(t, task)
	task.StartSequencer()
	mon := newMonitor(task, nil, nil, rio)

	sampled := make(chan struct{})
	resume := make(chan struct{})
	rio.arm(&rio.onStatus, func() {
		close(sampled)
		<-resume
	})
	monDone := make(chan struct{})
	go func() {
		mon.checkEstop()
		close(monDone)
	}()
	<-sampled // the monitor holds a high sample, taken with the state On

	if err := task.SetState(int32(StateEstop)); err != nil {
		t.Fatalf("SetState(Estop): %v", err)
	}
	close(resume)
	<-monDone

	if st := stateOf(task); st != StateEstop {
		t.Fatalf("state = %s with user-enable-out and emc-enable-in low, want estop "+
			"(a sample from before the estop request was applied after it)", st)
	}
}

// TestEstop_ResetDuringDelayedEstop: emc-enable-in follows user-enable-out
// late (a relay). After a commanded estop the state shows estop-reset while
// emc-enable-in is still high, as in 2.9; an estop reset made then must still
// send the estop-off, and the relay dropping late must not undo that reset.
func TestEstop_ResetDuringDelayedEstop(t *testing.T) {
	task, _, _, _, _ := newMonitorTestTask(t)
	rio := newRelayIO(false)
	rio.install(task)
	rio.setEstop(false) // enable chain closed, user-enable-out about to go high
	bringUp(t, task)
	task.StartSequencer()
	mon := newMonitor(task, nil, nil, rio)

	if err := task.SetState(int32(StateEstop)); err != nil {
		t.Fatalf("SetState(Estop): %v", err)
	}
	// The relay has not dropped: the state follows emc-enable-in.
	mon.checkEstop()
	if st := stateOf(task); st != StateEstopReset {
		t.Fatalf("state = %s with emc-enable-in still high, want estop-reset", st)
	}

	if err := task.SetState(int32(StateEstopReset)); err != nil {
		t.Fatalf("SetState(EstopReset): %v", err)
	}
	if got := rio.lastRequest(); got != "estop-off" {
		t.Fatalf("last request on user-enable-out = %q after the estop reset, want estop-off", got)
	}

	// The relay drops late, on the estop requested before the reset.
	rio.setEstop(true)
	mon.checkEstop()
	if st := stateOf(task); st != StateEstop {
		t.Fatalf("state = %s with emc-enable-in low, want estop", st)
	}
	if got := rio.lastRequest(); got != "estop-off" {
		t.Fatalf("last request on user-enable-out = %q after the late relay drop, want estop-off "+
			"(the drop answered the estop before the reset, it must not undo the reset)", got)
	}

	// The relay closes again on the reset.
	rio.setEstop(false)
	mon.checkEstop()
	if st := stateOf(task); st != StateEstopReset {
		t.Fatalf("state = %s once emc-enable-in is high again, want estop-reset", st)
	}
}

// TestEstop_ExternalEstopWhileOffLatches: an estop task did not ask for --
// emc-enable-in dropping after an estop reset it answered -- still latches
// user-enable-out low while the machine is off, so it holds until the next
// estop reset. Holds right from start-up: the reset itself sees the estop
// iocontrol starts in.
func TestEstop_ExternalEstopWhileOffLatches(t *testing.T) {
	task, _, _, _, ep := newMonitorTestTask(t)
	rio := newRelayIO(true)
	rio.install(task)
	mon := newMonitor(task, nil, nil, rio)

	if err := task.SetState(int32(StateEstopReset)); err != nil {
		t.Fatalf("SetState(EstopReset): %v", err)
	}
	if st := stateOf(task); st != StateEstopReset {
		t.Fatalf("state = %s after the estop reset, want estop-reset", st)
	}

	rio.setEstop(true) // the enable chain opens outside task
	mon.checkEstop()
	if st := stateOf(task); st != StateEstop {
		t.Fatalf("state = %s with emc-enable-in low, want estop", st)
	}
	if got := rio.lastRequest(); got != "estop" {
		t.Errorf("last request on user-enable-out = %q, want estop (latched)", got)
	}
	if errs := ep.getErrors(); len(errs) > 0 {
		t.Errorf("operator errors %v, want none (the machine was off)", errs)
	}
}
