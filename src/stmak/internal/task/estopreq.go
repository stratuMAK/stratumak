// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import "sync"

// enableOutPhase follows user-enable-out from task's side: the level task last
// requested and what emc-enable-in has shown since. emc-enable-in may follow the
// request at once (a HAL loopback), after a delay (estop_latch, a safety
// relay), or not at all (wired to an external chain only). Task cannot tell
// these apart, so a level on emc-enable-in counts as the answer to a request
// only when the order of the samples proves it.
type enableOutPhase int

const (
	// estopSent: estop requested (user-enable-out low), emc-enable-in not seen
	// low since. iocontrol starts with user-enable-out low.
	estopSent enableOutPhase = iota
	// estopSeen: estop requested and emc-enable-in seen low since.
	estopSeen
	// resetBlind: estop-off requested while the estop before it had never shown
	// on emc-enable-in. A high may be emc-enable-in that has not dropped yet,
	// and a low may be that estop arriving late: neither answers the reset
	// until a low has been seen.
	resetBlind
	// resetSent: estop-off requested and the estop before it seen; emc-enable-in
	// not seen high since.
	resetSent
	// enableUp: estop-off requested and emc-enable-in seen high since. A low
	// now is an estop task did not ask for.
	enableUp
)

// estopRequested reports whether the last request on user-enable-out was estop.
func (p enableOutPhase) estopRequested() bool {
	return p == estopSent || p == estopSeen
}

// enableOutState is Task.enableOut, guarded by Task.mu.
type enableOutState struct {
	phase enableOutPhase
	// gen is odd while a request is in flight -- from before its
	// EstopOn/EstopOff call until its caller has committed the outcome -- and
	// moves at both edges. A sample of emc-enable-in taken by anyone but the
	// request's owner is current only if gen was even when it was taken and
	// has not moved since: otherwise the pin may have changed under it.
	gen uint64
	// idle is signalled when a request ends (a Cond on Task.mu).
	idle *sync.Cond
}

// beginEnableOutLocked claims user-enable-out for one request: estop (EstopOn)
// or estop-off (EstopOff). It waits while another request is in flight, so the
// requests reach the pin in the order they are recorded here. Must hold t.mu
// (released while waiting). The caller sends the request without t.mu and then
// calls endEnableOutLocked; until then, samples it takes itself are current.
func (t *Task) beginEnableOutLocked(estop bool) {
	e := &t.enableOut
	if e.idle == nil {
		e.idle = sync.NewCond(&t.mu)
	}
	for e.gen&1 != 0 {
		e.idle.Wait()
	}
	e.gen++
	switch {
	case estop:
		e.phase = estopSent
	case e.phase == estopSeen:
		e.phase = resetSent
	case e.phase == estopSent:
		e.phase = resetBlind
	}
	// An estop-off while estop-off is already requested keeps what is known.
}

// endEnableOutLocked releases the request claimed by beginEnableOutLocked.
// Must hold t.mu; whatever the caller commits in the same hold is ordered
// before any sample the monitor can still use.
func (t *Task) endEnableOutLocked() {
	t.enableOut.gen++
	t.enableOut.idle.Broadcast()
}

// noteEnableInLocked records a current sample of emc-enable-in (estop: the pin
// is low). Must hold t.mu.
func (t *Task) noteEnableInLocked(estop bool) {
	e := &t.enableOut
	switch {
	case estop && e.phase == estopSent:
		e.phase = estopSeen
	case estop && (e.phase == resetBlind || e.phase == enableUp):
		e.phase = resetSent
	case !estop && e.phase == resetSent:
		e.phase = enableUp
	}
}

// sampleEnableIn reads emc-enable-in (estop: the pin is low) for the owner of
// an in-flight request, between beginEnableOutLocked and endEnableOutLocked,
// without t.mu. ok is false when there is no reader or the read failed.
func sampleEnableIn(r IOStatusReader) (estop, ok bool) {
	if r == nil {
		return false, false
	}
	st, err := r.GetIOFullStatus()
	if err != nil {
		return false, false
	}
	return st.Estop, true
}

// sampleCurrentLocked reads emc-enable-in outside a request. ok is false when
// the sample is not current -- a request was in flight or started while it was
// read, so the pin may have moved under it -- or could not be taken. Must hold
// t.mu; it is released during the read and held again on return.
func (t *Task) sampleCurrentLocked(r IOStatusReader) (estop, ok bool) {
	gen := t.enableOut.gen
	if gen&1 != 0 {
		return false, false
	}
	t.mu.Unlock()
	estop, ok = sampleEnableIn(r)
	t.mu.Lock()
	return estop, ok && t.enableOut.gen == gen
}
