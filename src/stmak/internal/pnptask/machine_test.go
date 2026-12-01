// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// License: GPL Version 2
package pnptask

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motctl"
	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motstat"
	"github.com/stratuMAK/stratumak/src/stmak/internal/motsetup"
	"github.com/stratuMAK/stratumak/src/stmak/internal/pnptask/dztest"
	"github.com/stratuMAK/stratumak/src/stmak/pkg/hal"
)

// fakeMotion is a scripted motion stack: it answers the motctl commands and
// motstat reads the control loop makes, and simulates just enough of motmod to
// drive the state machine — an enable that shows up in status, mode switches
// that take, and a home sequence that runs for a configurable number of cycles.
//
// It is deliberately simple-minded about ordering (a mutex around everything):
// the control loop calls it from one goroutine and the test from another, and
// what the tests assert is which commands arrived, not how fast.
type fakeMotion struct {
	mu sync.Mutex

	st     motstat.MotionStatus
	posFb  motstat.Pose
	posCmd motstat.Pose

	numJoints int

	// Scripting knobs.
	refuseEnable bool // Enable() is accepted but never shows up in status
	homingCycles int  // how many status reads report "homing" before homed
	statusErr    error
	// statusErrCycles, when > 0, ends statusErr after that many servo
	// cycles (cycle, run before each one by the fixture): a glitch whose
	// length is servo time, like the staleness it is judged against.
	statusErrCycles int

	// moveCycles is how many status reads a dispatched move stays in flight
	// before it reports drained; 0 completes it instantly, which is what most
	// cases want (they are about the sequence, not about the travel time).
	moveCycles int
	moving     int

	// held keeps every dispatched move in flight until release(): for the
	// cases that act in the middle of a move (an estop, a station clearing),
	// the window then stays open for as many cycles as the case takes to get
	// there, instead of closing after a fixed number of them.
	// holdWhen engages the hold from the control goroutine itself, at the
	// first move dispatched while it reports true.
	held     bool
	holdWhen func() bool

	// clock, when set, is the servo time of the cycle the cycle function
	// last ran: what a dispatched move is stamped with.
	clock func() time.Duration

	// inflight are the ids of the dispatched moves not yet done, oldest
	// first; status Id is the oldest's (the one running), the last one's
	// once drained. advance() finishes the running one by hand.
	inflight []int32

	// onMove, if set, sees every dispatched move (f.mu held): for the cases
	// that need the module's state at the moment a move was commanded.
	onMove func(moveCall)
	// onAbort, if set, runs when Abort arrives (f.mu held).
	onAbort func()

	// homingGapFrom/homingGapLen script a HOME_SEQUENCE group handover: for
	// homingGapLen status reads, starting when the countdown reaches
	// homingGapFrom, no joint reports Homing although the sequence is still
	// running — the window motmod exposes between sequence groups.
	homingGapFrom int
	homingGapLen  int

	// Recorded calls.
	calls     []string
	jogs      []jogCall
	homeCmds  []int32
	moves     []moveCall
	termConds []termCall
}

type jogCall struct {
	axis int32
	vel  float64
	stop bool
}

// moveCall is one dispatched SetLine or SetCircle: where to and under which
// limits.
type moveCall struct {
	pos       motctl.Pose
	vel       float64
	iniMaxvel float64
	acc       float64
	// arc: a SetCircle about center, counter-clockwise for turn 0 and
	// clockwise for turn -1, with normal.
	arc      bool
	center   motctl.Cartesian
	normal   motctl.Cartesian
	turn     int32
	id       int32
	termCond int32
	// at is the servo time of the cycle that dispatched the move
	// (fakeMotion.clock), for the cases that order it against the sim's
	// feedback.
	at time.Duration
}

type termCall struct {
	cond      int32
	tolerance float64
}

func newFakeMotion(numJoints int) *fakeMotion {
	f := &fakeMotion{numJoints: numJoints}
	f.st.MotionState = motstat.MOTION_DISABLED
	// A machine standing still with an empty queue, which is what every job
	// starts from.
	f.st.Inpos = 1
	return f
}

func (f *fakeMotion) record(name string) {
	f.calls = append(f.calls, name)
}

// --- motstat ---

func (f *fakeMotion) GetStatus() (motstat.MotionStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return motstat.MotionStatus{}, f.statusErr
	}
	if f.moving > 0 && !f.held {
		f.moving--
		if f.moving == 0 {
			f.st.Inpos, f.st.QueueDepth = 1, 0
			if n := len(f.inflight); n > 0 {
				f.st.Id = f.inflight[n-1]
			}
			f.inflight = nil
		}
	}
	if f.homingCycles > 0 {
		f.homingCycles--
		inGap := f.homingGapFrom > 0 &&
			f.homingCycles <= f.homingGapFrom && f.homingCycles > f.homingGapFrom-f.homingGapLen
		switch {
		case f.homingCycles == 0:
			for j := 0; j < f.numJoints; j++ {
				f.st.Joints[j].Homing = 0
				f.st.Joints[j].Homed = 1
			}
		case inGap:
			for j := 0; j < f.numJoints; j++ {
				f.st.Joints[j].Homing = 0
			}
		default:
			for j := 0; j < f.numJoints; j++ {
				if f.st.Joints[j].Homed == 0 {
					f.st.Joints[j].Homing = 1
				}
			}
		}
	}
	return f.st, nil
}

func (f *fakeMotion) GetPosFb() (motstat.Pose, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posFb, nil
}

func (f *fakeMotion) GetPosCmd() (motstat.Pose, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posCmd, nil
}

// --- motctl: the commands the control loop issues ---

func (f *fakeMotion) Abort() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Abort")
	if f.onAbort != nil {
		f.onAbort()
	}
	// Motion stops and drops its queue: whatever was in flight, held or not,
	// is over.
	f.moving, f.held, f.holdWhen = 0, false, nil
	f.st.Inpos, f.st.QueueDepth = 1, 0
	f.inflight = nil
	return nil
}

func (f *fakeMotion) Enable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Enable")
	if !f.refuseEnable {
		f.st.Enabled = 1
		f.st.MotionState = motstat.MOTION_FREE
	}
	return nil
}

func (f *fakeMotion) Disable() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("Disable")
	f.st.Enabled = 0
	f.st.MotionState = motstat.MOTION_DISABLED
	return nil
}

func (f *fakeMotion) setMode(name string, state int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record(name)
	if f.st.Enabled != 0 {
		f.st.MotionState = state
	}
	return nil
}

func (f *fakeMotion) SetFree() error   { return f.setMode("SetFree", motstat.MOTION_FREE) }
func (f *fakeMotion) SetTeleop() error { return f.setMode("SetTeleop", motstat.MOTION_TELEOP) }
func (f *fakeMotion) SetCoord() error  { return f.setMode("SetCoord", motstat.MOTION_COORD) }

func (f *fakeMotion) JointHome(joint int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("JointHome")
	f.homeCmds = append(f.homeCmds, joint)
	if f.homingCycles == 0 {
		// Instant home, the sim config's behaviour (home switch always made).
		for j := 0; j < f.numJoints; j++ {
			f.st.Joints[j].Homed = 1
		}
		return nil
	}
	for j := 0; j < f.numJoints; j++ {
		f.st.Joints[j].Homing = 1
	}
	return nil
}

func (f *fakeMotion) JointUnhome(int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("JointUnhome")
	for j := 0; j < f.numJoints; j++ {
		f.st.Joints[j].Homed = 0
	}
	return nil
}

func (f *fakeMotion) JogCont(num int32, vel float64, _ int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("JogCont")
	f.jogs = append(f.jogs, jogCall{axis: num, vel: vel})
	return nil
}

func (f *fakeMotion) SetTermCond(cond int32, tolerance float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("SetTermCond")
	f.termConds = append(f.termConds, termCall{cond: cond, tolerance: tolerance})
	return nil
}

// SetLine takes the machine to the commanded pose. The position is applied at
// once — what these cases are about is which moves a job makes, in which order and
// under which limits, not how the machine gets there; moveCycles is for the one
// case that needs a move still in flight.
func (f *fakeMotion) SetLine(pos motctl.Pose, vel, iniMaxvel, acc float64, _, id int32, _ float64, _ int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("SetLine")
	f.dispatch(moveCall{pos: pos, vel: vel, iniMaxvel: iniMaxvel, acc: acc, id: id})
	return nil
}

// SetCircle is SetLine for an arc: the end pose is applied at once.
func (f *fakeMotion) SetCircle(pos motctl.Pose, center, normal motctl.Cartesian, turn int32, vel, iniMaxvel, acc float64, _, id int32, _ float64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("SetCircle")
	f.dispatch(moveCall{pos: pos, vel: vel, iniMaxvel: iniMaxvel, acc: acc, id: id,
		arc: true, center: center, normal: normal, turn: turn})
	return nil
}

// dispatch records a move and applies it; f.mu is held.
func (f *fakeMotion) dispatch(mc moveCall) {
	pos := mc.pos
	mc.termCond = -1
	if n := len(f.termConds); n > 0 {
		mc.termCond = f.termConds[n-1].cond
	}
	if f.clock != nil {
		mc.at = f.clock()
	}
	f.moves = append(f.moves, mc)
	if f.onMove != nil {
		f.onMove(mc)
	}
	f.posCmd = motstat.Pose{X: pos.X, Y: pos.Y, Z: pos.Z}
	f.posFb = f.posCmd
	if f.holdWhen != nil && f.holdWhen() {
		f.held, f.holdWhen = true, nil
	}
	if f.moveCycles > 0 || f.held {
		f.moving = max(f.moveCycles, 1)
		f.st.Inpos, f.st.QueueDepth = 0, 1
		f.inflight = append(f.inflight, mc.id)
		f.st.Id = f.inflight[0]
	} else {
		f.st.Inpos, f.st.QueueDepth = 1, 0
		f.inflight = nil
		f.st.Id = mc.id
	}
}

// advance finishes the running move of a held queue: status Id moves on to
// the next one.
func (f *fakeMotion) advance() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.inflight) > 1 {
		f.inflight = f.inflight[1:]
		f.st.Id = f.inflight[0]
	}
}

// runningID is the id status reports running.
func (f *fakeMotion) runningID() int32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st.Id
}

func (f *fakeMotion) JogAbort(num int32, _ int32) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("JogAbort")
	f.jogs = append(f.jogs, jogCall{axis: num, stop: true})
	return nil
}

// --- motctl: the configuration push (motsetup.MotionConfig), all no-ops ---

func (f *fakeMotion) SetVel(float64) error                  { return nil }
func (f *fakeMotion) SetVelLimit(float64) error             { return nil }
func (f *fakeMotion) SetAcc(float64) error                  { return nil }
func (f *fakeMotion) SetMaxFeedOverride(float64) error      { return nil }
func (f *fakeMotion) SetWorldHome(motctl.Pose) error        { return nil }
func (f *fakeMotion) SetProbeErrInhibit(int32, int32) error { return nil }
func (f *fakeMotion) SetupArcBlends(int32, int32, int32, int32, float64, float64) error {
	return nil
}
func (f *fakeMotion) JointActivate(int32) error                            { return nil }
func (f *fakeMotion) SetJointPositionLimits(int32, float64, float64) error { return nil }
func (f *fakeMotion) SetJointBacklash(int32, float64) error                { return nil }
func (f *fakeMotion) SetJointMaxFerror(int32, float64) error               { return nil }
func (f *fakeMotion) SetJointMinFerror(int32, float64) error               { return nil }
func (f *fakeMotion) SetJointVelLimit(int32, float64) error                { return nil }
func (f *fakeMotion) SetJointAccLimit(int32, float64) error                { return nil }
func (f *fakeMotion) SetJointJerkLimit(int32, float64) error               { return nil }
func (f *fakeMotion) SetJointHomingParams(int32, float64, float64, float64, float64, float64, int32, int32, int32) error {
	return nil
}
func (f *fakeMotion) SetJointComp(int32, float64, float64, float64) error { return nil }
func (f *fakeMotion) SetAxisPositionLimits(int32, float64, float64) error { return nil }
func (f *fakeMotion) SetAxisVelLimit(int32, float64, float64) error       { return nil }
func (f *fakeMotion) SetAxisAccLimit(int32, float64, float64) error       { return nil }
func (f *fakeMotion) SetAxisLockingJoint(int32, int32) error              { return nil }
func (f *fakeMotion) SetSpindleParams(int32, float64, float64, float64, float64, float64, int32, float64) error {
	return nil
}

// --- test helpers ---

// callList is the recorded call names; taking a copy under the lock is what
// keeps a failing assertion from racing the loop that is still running.
func (f *fakeMotion) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// locked runs fn with f.mu held: a test setting a knob or hook the control
// goroutine reads under the same lock (onMove, onAbort, ...).
func (f *fakeMotion) locked(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func (f *fakeMotion) setStatusErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusErr = err
	f.statusErrCycles = 0
}

// glitch fails every status read for the next n servo cycles.
func (f *fakeMotion) glitch(err error, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusErr, f.statusErrCycles = err, n
}

// glitchOver reports whether a glitch started by glitch has run out.
func (f *fakeMotion) glitchOver() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.statusErr == nil
}

// cycle advances the fake by one servo cycle (the fixture runs it before
// each run of the cycle function).
func (f *fakeMotion) cycle() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErrCycles > 0 {
		if f.statusErrCycles--; f.statusErrCycles == 0 {
			f.statusErr = nil
		}
	}
}

// setInFlight scripts a move in progress: status reports not-in-position for
// the given number of reads, then drained.
func (f *fakeMotion) setInFlight(cycles int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moving = cycles
	f.st.Inpos, f.st.QueueDepth = 0, 1
}

// setHomingCycles scripts the homing duration while the loop may already be
// reading — the counter lives under the same mutex GetStatus takes.
func (f *fakeMotion) setHomingCycles(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.homingCycles = n
}

func (f *fakeMotion) setHomingGap(from, length int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.homingGapFrom, f.homingGapLen = from, length
}

func (f *fakeMotion) called(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c == name {
			return true
		}
	}
	return false
}

func (f *fakeMotion) callCount(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == name {
			n++
		}
	}
	return n
}

func (f *fakeMotion) resetCalls() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = nil
	f.jogs = nil
	f.moves = nil
	f.termConds = nil
}

func (f *fakeMotion) lastJog() (jogCall, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.jogs) == 0 {
		return jogCall{}, false
	}
	return f.jogs[len(f.jogs)-1], true
}

func (f *fakeMotion) setMotionState(state int32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st.MotionState = state
}

func (f *fakeMotion) setPosFb(x, y float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posFb.X, f.posFb.Y = x, y
}

// setPos parks the machine at a position, feedback and command alike — where a
// homing sequence would leave it.
func (f *fakeMotion) setPos(x, y, z float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posCmd = motstat.Pose{X: x, Y: y, Z: z}
	f.posFb = f.posCmd
}

// moveList is the dispatched moves, copied under the lock.
func (f *fakeMotion) moveList() []moveCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]moveCall(nil), f.moves...)
}

// hold keeps every move dispatched from now on, and the one in flight, from
// completing until release.
func (f *fakeMotion) hold() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held = true
}

// holdFrom engages the hold at the first move dispatched while cond reports
// true. cond runs on the control goroutine, inside the dispatch.
func (f *fakeMotion) holdFrom(cond func() bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.holdWhen = cond
}

// release lets held moves run out (moveCycles, at least one status read).
func (f *fakeMotion) release() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.held, f.holdWhen = false, nil
}

func (f *fakeMotion) setMoveCycles(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.moveCycles = n
}

// machineFixture is a loaded module with a scripted motion stack and a running
// control loop, plus the pin plumbing the tests poke.
type machineFixture struct {
	t    *testing.T
	m    *pnptaskModule
	mot  *fakeMotion
	name string
	// sim is the simulated gripper/fixture feedback, when the fixture asked
	// for one (fixtureOpts.sim / simulate).
	sim *machineSim
	// mark is the module's handshake count when request raised start-job.
	mark uint32
	// feed is the fake mot provider the leg feed goes to (attachFeed).
	feed *dztest.FakeMot
	// ls takes turns with the loop (driveRT); nil with fixtureOpts.servo.
	ls *lockstep
}

// lockstep makes the control loop and the test take turns, one servo cycle at
// a time. The loop is the servo thread here (rtIO.runRT): every run of the
// cycle function waits until the test grants it, and the loop says it is
// parked -- done with everything the previous cycle brought, waiting for the
// next -- before it waits. The test reads and writes only while the loop is
// parked, so what it sees is fixed by the cycles it granted, not by how the
// scheduler ran two goroutines: a case passes or fails the same way on an
// idle laptop and on a CI runner compiling a hundred packages beside it. The
// channel handoffs order every write of one side before every read of the
// other, so the world model, the sim and the pins need no further locking
// between the two.
//
// Time in a case is servo time, 1 ms per granted cycle. Wall time is left
// only as the guard that names a loop that never comes back (lockstepHang).
type lockstep struct {
	t     *testing.T
	idle  chan struct{} // the loop, parked, offers its next cycle
	grant chan struct{} // the test grants it
	done  <-chan struct{}
	// parked: the loop's offer has been taken and the cycle not yet granted.
	parked bool
}

// lockstepHang bounds the wall time the loop may take to come back to its
// next cycle. It is a hang guard: a cycle and the loop's work on it take
// microseconds, and a passing case never spends any of it.
const lockstepHang = 60 * time.Second

// driveRT installs the lockstep: the tick hook already installed (the sim)
// steps right before each run -- the hardware answers, the function samples.
// It runs the function once now, so startControl finds a first frame. Call it
// after the sim is hooked and before startControl, and attach the loop with
// lockstep.started after.
//
// Once the loop is told to stop, its runs no longer wait for a grant: the
// shutdown runs to its end (park, the last commit) whatever the test does.
func driveRT(t *testing.T, m *pnptaskModule) *lockstep {
	inner := m.tickHook
	m.tickHook = nil
	l := &lockstep{t: t, idle: make(chan struct{}), grant: make(chan struct{})}
	m.rt.runRT = func() {
		// m.ctl is set before the loop goroutine starts, and only the loop
		// runs this.
		stop := m.ctl.stop
		select {
		case l.idle <- struct{}{}:
			select {
			case <-l.grant:
			case <-stop:
			}
		case <-stop:
		}
		if inner != nil {
			inner()
		}
		m.rt.invoke()
	}
	m.rt.wakeEveryCycle = true
	m.rt.invoke()
	return l
}

// runByHand is for the cases that call the control's methods on the test
// goroutine, without a loop goroutine: every wait runs the cycle function
// itself, back to back. One goroutine, so nothing to take turns with. It runs
// the function once now, for a first frame.
func runByHand(m *pnptaskModule) {
	m.rt.runRT = m.rt.invoke
	m.rt.wakeEveryCycle = true
	m.rt.invoke()
}

// started attaches the running loop and waits until it is parked.
func (l *lockstep) started(m *pnptaskModule) {
	l.t.Helper()
	l.done = m.ctl.done
	l.park()
}

// park waits until the loop has done its work and offers the next cycle. A
// loop that has ended offers none, and there is nothing left to wait for.
func (l *lockstep) park() {
	l.t.Helper()
	if l.parked {
		return
	}
	hang := time.NewTimer(lockstepHang)
	defer hang.Stop()
	select {
	case <-l.idle:
		l.parked = true
	case <-l.done:
	case <-hang.C:
		l.t.Fatalf("the control loop did not come back to its next cycle within %v", lockstepHang)
	}
}

// step grants the loop one servo cycle and waits until it has acted on it.
func (l *lockstep) step() {
	l.t.Helper()
	l.park()
	select {
	case l.grant <- struct{}{}:
	case <-l.done:
		l.t.Fatal("a cycle asked of a control loop that has ended")
	}
	l.parked = false
	l.park()
}

// attachFeed gives the fixture's cycle function the fake mot provider with its
// trajectory intake (dztest), and hands what it is fed to the scripted motion
// after every run: the leg feed's records reach fakeMotion one per servo
// cycle, as they reach motmod, and keep the names motctl's calls had
// (SetTermCond, SetLine, SetCircle). The fake reports no position, so the
// dead-zone pins stay "not clear" as without a provider. Call it before
// driveRT or servoThread, so its cleanup runs after theirs.
func attachFeed(t *testing.T, m *pnptaskModule, mot *fakeMotion) *dztest.FakeMot {
	fm := dztest.NewFakeMot()
	fm.EnableTraj()
	fm.Set(0, 0, false)
	m.deadzone.setMot(fm.Ptr())
	m.rt.afterInvoke = func() { replayFed(t, fm, mot) }
	t.Cleanup(func() {
		m.rt.afterInvoke = nil
		m.deadzone.setMot(nil)
		fm.Free()
	})
	return fm
}

// replayFed hands the scripted motion what the fake provider was fed.
func replayFed(t *testing.T, fm *dztest.FakeMot, mot *fakeMotion) {
	fed, err := fm.Take()
	if err != nil {
		t.Error(err)
	}
	for _, f := range fed {
		pos := motctl.Pose{X: f.Pos[0], Y: f.Pos[1], Z: f.Pos[2], A: f.Pos[3], B: f.Pos[4],
			C: f.Pos[5], U: f.Pos[6], V: f.Pos[7], W: f.Pos[8]}
		switch f.Kind {
		case dztest.FedTermCond:
			_ = mot.SetTermCond(f.Cond, f.Tolerance)
		case dztest.FedLine:
			_ = mot.SetLine(pos, f.Vel, f.IniMaxvel, f.Acc, f.MotionType, f.ID, f.FeedMm, f.Turn)
		case dztest.FedCircle:
			center := motctl.Cartesian{X: f.Center[0], Y: f.Center[1], Z: f.Center[2]}
			normal := motctl.Cartesian{X: f.Normal[0], Y: f.Normal[1], Z: f.Normal[2]}
			_ = mot.SetCircle(pos, center, normal, f.Turn, f.Vel, f.IniMaxvel, f.Acc, f.MotionType, f.ID, f.FeedMm)
		}
	}
}

// servoThread leaves the loop on the doorbell, as in production: it sleeps in
// bell.Wait until the cycle function rings, instead of running the function
// itself. The test is the servo thread (machineFixture.invoke), so how many
// cycles pass is up to the case; no wall-clock stall may count the function as
// gone while the test is between two runs.
func servoThread(m *pnptaskModule) {
	m.timing.rtStall = time.Hour
	m.rt.invoke() // a first frame for startControl
}

// servo lets d of servo time pass (1 ms per cycle), the loop acting on every
// cycle of it.
func (f *machineFixture) servo(d time.Duration) {
	f.t.Helper()
	for n := int(d / time.Millisecond); n > 0; n-- {
		f.step()
	}
}

// jogIniSection gives the axes a max velocity, so the clamp has something to
// clamp to. Joint sections keep the config push happy on the way through.
const machineIniAxes = `
[AXIS_X]
MAX_VELOCITY = 800
MAX_ACCELERATION = 4000
[AXIS_Y]
MAX_VELOCITY = 500
MAX_ACCELERATION = 4000
[AXIS_Z]
MAX_VELOCITY = 300
MAX_ACCELERATION = 3000
[JOINT_0]
MAX_VELOCITY = 800
[JOINT_1]
MAX_VELOCITY = 500
[JOINT_2]
MAX_VELOCITY = 300
`

func newMachineFixture(t *testing.T, args ...string) *machineFixture {
	return newMachineFixtureOpts(t, fixtureOpts{args: args})
}

// newMachineFixtureWith is newMachineFixture with a configuration tweak.
func newMachineFixtureWith(t *testing.T, tweak func(*Config), args ...string) *machineFixture {
	return newMachineFixtureOpts(t, fixtureOpts{tweak: tweak, args: args})
}

// fixtureOpts are the hooks a case needs before the control loop exists: after
// it starts, the config and the world model belong to the control goroutine.
type fixtureOpts struct {
	// tweak adjusts the parsed configuration.
	tweak func(*Config)
	// prep runs last, with the pins exported and the motion stack plugged in but
	// the loop not yet started — where a test seeds pins or attaches
	// persistence.
	prep func(*testing.T, *pnptaskModule)
	args []string
	// ini is appended to the fixture INI — for the cases that need a station
	// the shared config does not have (§8's chain needs two process stations).
	ini string
	// files is the testdata drawing behind each configured dead-zone file name,
	// for the cases where the two scenes have to disagree. Nil is both clear.
	// It has to be an option rather than a call before the fixture: the
	// planners are built when the module loads, so the drawings must already be
	// in place by then.
	files map[string]string
	// sim arms the simulated gripper/fixture before it publishes for the first
	// time, and asks for one: for a knob that has to judge a close command
	// issued before the loop exists — a close output seeded by prep, or one
	// re-driven from a persisted held record.
	sim func(*machineSim)
	// simulate attaches the simulated gripper/fixture without arming anything
	// (job fixtures always have it).
	simulate bool
	// servo leaves the loop on the doorbell as in production, the test
	// running the cycle function (servoThread, invoke), instead of the
	// lockstep (driveRT). The waiting helpers need the lockstep.
	servo bool
}

// newMachineFixtureOpts loads a module, hands it a scripted motion stack and
// starts the control loop.
func newMachineFixtureOpts(t *testing.T, o fixtureOpts) *machineFixture {
	t.Helper()
	if o.files != nil {
		setupPathsWith(t, o.files)
	} else {
		setupPaths(t)
	}
	name := testInstanceName(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections+o.ini, name, o.args...)
	if o.tweak != nil {
		o.tweak(m.cfg)
	}

	mot := newFakeMotion(m.cfg.NumJoints)
	mot.clock = func() time.Duration { return time.Duration(m.rt.bell.Cycle()) * time.Millisecond }
	m.mc, m.ms = mot, mot
	feed := attachFeed(t, m, mot)
	if o.prep != nil {
		o.prep(t, m)
	}
	var sim *machineSim
	if o.simulate || o.sim != nil {
		sim = newMachineSim(m, o.sim)
	}
	var ls *lockstep
	if o.servo {
		servoThread(m)
	} else {
		// The fake motion stack counts servo cycles too (fakeMotion.cycle),
		// ahead of whatever the fixture already simulates.
		sim := m.tickHook
		m.tickHook = func() {
			mot.cycle()
			if sim != nil {
				sim()
			}
		}
		ls = driveRT(t, m)
	}
	if err := m.startControl(); err != nil {
		t.Fatalf("startControl: %v", err)
	}
	t.Cleanup(m.Stop)
	if ls != nil {
		ls.started(m)
	}
	return &machineFixture{t: t, m: m, mot: mot, feed: feed, name: name, sim: sim, ls: ls}
}

// step grants the loop one servo cycle and returns once it has acted on it.
func (f *machineFixture) step() {
	f.t.Helper()
	if f.ls == nil {
		f.t.Fatal("step needs the lockstep (not fixtureOpts.servo)")
	}
	f.ls.step()
}

// invoke runs the cycle function n times, as the servo thread would
// (fixtureOpts.servo).
func (f *machineFixture) invoke(n int) {
	for i := 0; i < n; i++ {
		f.m.rt.invoke()
	}
}

// setBit and setFloat write an input pin the way halcmd setp would: the pins
// are unconnected here, so the write lands in the pin's own value cell. Reads
// go the other way, through the HAL name table, so the tests also pin down the
// exported pin names.
func (f *machineFixture) setBit(pin *hal.Pin[bool], v bool) { pin.Set(v) }

func (f *machineFixture) setFloat(pin *hal.Pin[float64], v float64) { pin.Set(v) }

// cycles lets the control loop act on n more samples, each one taken after
// the previous.
func (f *machineFixture) cycles(n uint32) {
	f.t.Helper()
	for i := uint32(0); i < n; i++ {
		f.sampled()
	}
}

// sampled waits until the control loop has acted on every input written before
// the call: sync names a cycle after the one the cycle pin showed at the call,
// whose run sampled the pins after the write (the sync pin). This is what
// holding a level is for — a level the loop never samples is no edge at all,
// and the case fails somewhere later with no hint that a button press went
// missing.
func (f *machineFixture) sampled() {
	f.t.Helper()
	c0 := uint32(f.get("cycle"))
	f.eventually("the loop to sample", func() bool {
		return int32(uint32(f.get("sync"))-c0) > 0
	})
}

// request raises start-job as a new request: low first, until the loop has
// seen the low, so the high is an edge the cycle function accepts.
func (f *machineFixture) request() {
	f.t.Helper()
	f.m.pins.startJob.Set(false)
	f.sampled()
	f.mark = f.m.handshakes.Load()
	f.m.pins.startJob.Set(true)
}

// ended reports whether the loop has ended a job or park since request, and
// busy is down: the handshake is complete.
func (f *machineFixture) ended() bool {
	return f.m.handshakes.Load() != f.mark && !f.bit("busy")
}

// pulse drives an edge-triggered input low, gives the loop time to see the low,
// and drives it high again — the edge detection compares consecutive cycles, so
// a low/high pair inside one cycle is no edge at all.
func (f *machineFixture) pulse(pin *hal.Pin[bool]) {
	f.t.Helper()
	pin.Set(false)
	f.sampled()
	pin.Set(true)
}

// press is pulse followed by the release — a whole button press. Both halves
// are held: a caller that has no observable effect to wait for cannot simply
// drive the pin low again.
func (f *machineFixture) press(pin *hal.Pin[bool]) {
	f.t.Helper()
	f.pulse(pin)
	f.sampled()
	pin.Set(false)
}

func (f *machineFixture) get(pin string) float64 {
	f.t.Helper()
	v, ok := hal.LookupValue(f.name + "." + pin)
	if !ok {
		f.t.Fatalf("pin %s not found", pin)
	}
	return v
}

func (f *machineFixture) bit(pin string) bool { return f.get(pin) != 0 }

// eventuallyCycles bounds a wait for something that is supposed to happen, in
// servo cycles: 60 s of servo time. Far beyond anything a case waits for --
// it turns a case that never gets there into a named failure -- and cheap to
// run out: a granted cycle costs microseconds, whatever the host is doing.
const eventuallyCycles = 60000

// eventually grants the loop one cycle at a time until cond holds. cond is
// checked with the loop parked, so it sees one consistent state: the first
// cycle at which it holds, the same on every run.
func (f *machineFixture) eventually(what string, cond func() bool) {
	f.t.Helper()
	for i := 0; i < eventuallyCycles; i++ {
		if cond() {
			return
		}
		f.step()
	}
	if cond() {
		return
	}
	f.t.Fatalf("%s: not within %d servo cycles", what, eventuallyCycles)
}

// waitRestored waits for a manual close over a retained record to be judged
// material (§8.1): the record comes back, and the holds/origin-id pins publish
// it. Waiting on that rather than counting out the settle window is what keeps
// these cases independent of the window's exact length.
func (f *machineFixture) waitRestored(pk int, station uint32) {
	f.t.Helper()
	holds, origin := fmt.Sprintf("picker.%d.holds", pk), fmt.Sprintf("picker.%d.origin-id", pk)
	f.eventually(fmt.Sprintf("picker %d's record restored from station %d", pk, station),
		func() bool { return f.bit(holds) && f.get(origin) == float64(station) })
}

// waitDropped is the other outcome: the close gripped nothing, so the record is
// forgotten and the picker stays closed (the operator closed it; the next
// pick's openForPick opens it). No pin tells a dropped record from a retained
// one (holds is low for both), but the judgement is a deadline in servo time
// (settleTime) that the close command starts, so once that much has passed
// since the gripper reported fully closed it is in. The caller
// proves the record gone, by a job that runs or by the world model.
func (f *machineFixture) waitDropped(pk int) {
	f.t.Helper()
	holds, close, closed := fmt.Sprintf("picker.%d.holds", pk),
		fmt.Sprintf("picker.%d.close", pk), fmt.Sprintf("picker.%d.closed", pk)
	f.eventually(fmt.Sprintf("picker %d to report fully closed", pk),
		func() bool { return f.bit(closed) })
	f.servo(settleTime(f.m.pins.pickSettleTime.Get()) + 2*time.Millisecond)
	if !f.bit(close) || f.bit(holds) {
		f.t.Fatalf("picker %d after the verdict: close=%v holds=%v, want it left closed and holding nothing",
			pk, f.bit(close), f.bit(holds))
	}
}

// consistently checks cond on each of 20 samples -- for the assertions that
// something did NOT happen. What it proves is that much: the same 20 samples
// on every run. Whether 20 is long enough for the thing to have happened is
// the case's to argue.
func (f *machineFixture) consistently(what string, cond func() bool) {
	f.t.Helper()
	for i := 0; i < 20; i++ {
		f.cycles(1)
		if !cond() {
			f.t.Fatalf("%s: stopped holding after %d cycles", what, i)
		}
	}
}

// stopped joins the control goroutine and hands back the world model. Reading
// the model while the loop runs would be a data race — it belongs to that
// goroutine — so a test that has to inspect it stops the module first. Stop
// tolerates being called again by the fixture's cleanup.
func (f *machineFixture) stopped() *world {
	f.t.Helper()
	f.m.Stop()
	return f.m.world
}

// machineOn brings the fixture to the state most cases start from: enabled and
// homed.
func (f *machineFixture) machineOn() {
	f.t.Helper()
	f.setBit(f.m.pins.machineOn, true)
	f.eventually("machine-is-on", func() bool { return f.bit("machine-is-on") })
}

func (f *machineFixture) homed() {
	f.t.Helper()
	f.machineOn()
	f.setBit(f.m.pins.home, true)
	f.eventually("homed", func() bool { return f.bit("homed") })
	f.setBit(f.m.pins.home, false)
}

// ---------------------------------------------------------------------------

// cycle counts the cycle function's runs, and sync follows it: what a driver
// waits for instead of holding a pin for a guessed time.
func TestSyncAdvances(t *testing.T) {
	f := newMachineFixture(t)
	c0 := uint32(f.get("cycle"))
	f.eventually("sync past the cycle at the start", func() bool {
		return int32(uint32(f.get("sync"))-c0) > 0
	})
}

// machine-on high enables motion, and machine-is-on only goes high once motion
// itself reports enabled.
func TestMachineEnable(t *testing.T) {
	f := newMachineFixture(t)
	f.consistently("machine off until asked", func() bool { return !f.bit("machine-is-on") })

	f.machineOn()
	if !f.mot.called("Enable") {
		t.Error("Enable was not commanded")
	}

	// And machine-on going low takes it back down, aborting motion first.
	f.setBit(f.m.pins.machineOn, false)
	f.eventually("machine off", func() bool { return !f.bit("machine-is-on") })
	if !f.mot.called("Disable") {
		t.Error("Disable was not commanded")
	}
}

// An enable motion never confirms must not leave machine-is-on set: the PLC
// interlocks on that pin, and a machine that reports itself on while motion is
// disabled is one that swallows the next job.
func TestMachineEnableRefused(t *testing.T) {
	f := newMachineFixtureOpts(t, fixtureOpts{prep: func(_ *testing.T, m *pnptaskModule) {
		m.mc.(*fakeMotion).refuseEnable = true // before the loop reads it
	}})

	f.setBit(f.m.pins.machineOn, true)
	f.eventually("MOTION_ERROR", func() bool { return f.get("error-id") == float64(errMotionError) })
	if f.bit("machine-is-on") {
		t.Error("machine-is-on set although motion never reported enabled")
	}
}

// Estop aborts and disables motion and releases the pickers (D14) — the one
// event that drops held material.
func TestEstopAbortsAndReleasesPickers(t *testing.T) {
	f := newMachineFixture(t, "pickers=2")
	f.machineOn()

	// Something is held.
	f.setBit(f.m.pins.autoEnable, false)
	f.setBit(f.m.pins.pickers[0].manualClose, true)
	f.eventually("picker closed", func() bool { return f.bit("picker.0.close") })

	f.mot.resetCalls()
	f.setBit(f.m.pins.estopOn, true)
	f.eventually("machine-is-on low", func() bool { return !f.bit("machine-is-on") })
	if !f.mot.called("Abort") || !f.mot.called("Disable") {
		t.Errorf("estop did not abort and disable motion: %v", f.mot.callList())
	}
	if f.bit("picker.0.close") {
		t.Error("estop did not release the picker")
	}
	// Manual picker control is inhibited while estop is active.
	f.pulse(f.m.pins.pickers[0].manualClose)
	f.consistently("picker stays released in estop", func() bool { return !f.bit("picker.0.close") })
}

// Clearing estop must NOT bring the machine back by itself: machine-on is a
// request, and a level still high from before the estop is not one.
func TestEstopClearRequiresMachineOnCycle(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.setBit(f.m.pins.estopOn, true)
	f.eventually("off", func() bool { return !f.bit("machine-is-on") })

	f.setBit(f.m.pins.estopOn, false)
	f.consistently("stays off while machine-on was never cycled", func() bool {
		return !f.bit("machine-is-on")
	})

	f.pulse(f.m.pins.machineOn)
	f.eventually("back on after cycling machine-on", func() bool { return f.bit("machine-is-on") })
}

// A machine-on edge made DURING estop is not a request that survives it: the
// post-estop rule is a fresh cycle (§6.2), and a latched pre-reset edge powering
// the servos the instant the estop chain closes is a restart-interlock hole.
func TestMachineOnEdgeDuringEstopNotLatched(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.setBit(f.m.pins.estopOn, true)
	f.eventually("off in estop", func() bool { return !f.bit("machine-is-on") })

	// The PLC cycles machine-on while estop is still active.
	f.pulse(f.m.pins.machineOn)
	f.sampled()

	f.setBit(f.m.pins.estopOn, false)
	f.consistently("stays off after estop clears", func() bool { return !f.bit("machine-is-on") })

	// A cycle made after the estop cleared is the real request.
	f.pulse(f.m.pins.machineOn)
	f.eventually("enabled by a post-estop cycle", func() bool { return f.bit("machine-is-on") })
}

// A manual picker press during estop must not actuate when estop clears: the
// pickers were just force-opened on purpose (D14), and a stale re-grip closes a
// gripper over a workspace someone may be clearing.
func TestManualPickerPressDuringEstopNotLatched(t *testing.T) {
	f := newMachineFixture(t)
	f.setBit(f.m.pins.autoEnable, false)
	f.setBit(f.m.pins.estopOn, true)
	f.sampled()

	f.pulse(f.m.pins.pickers[0].manualClose)
	f.sampled()

	f.setBit(f.m.pins.estopOn, false)
	f.consistently("press during estop stays dead after clear", func() bool {
		return !f.bit("picker.0.close")
	})

	f.pulse(f.m.pins.pickers[0].manualClose)
	f.eventually("fresh press closes", func() bool { return f.bit("picker.0.close") })
}

// An error-reset pulsed while NO fault is latched is a no-op, not a stored
// credit: it must not clear a fault raised later (the PLC would see a failed
// job with clean error pins and call it success).
func TestErrorResetWithoutFaultNotLatched(t *testing.T) {
	f := newMachineFixture(t)
	f.pulse(f.m.pins.errorReset)
	f.sampled()
	f.setBit(f.m.pins.errorReset, false)

	// Now a fault: homing with the machine off.
	f.setBit(f.m.pins.home, true)
	f.eventually("MACHINE_OFF latched", func() bool { return f.get("error-id") == float64(errMachineOff) })
	f.consistently("the pre-fault reset pulse does not clear it", func() bool {
		return f.bit("error")
	})

	// A reset made with the fault present clears it.
	f.pulse(f.m.pins.errorReset)
	f.eventually("cleared by a real reset", func() bool { return !f.bit("error") })
}

// machine-on going low keeps whatever the pickers hold (D14): only estop drops
// material.
func TestMachineOffKeepsPickerState(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.setBit(f.m.pins.autoEnable, false)
	f.setBit(f.m.pins.pickers[0].manualClose, true)
	f.eventually("picker closed", func() bool { return f.bit("picker.0.close") })

	f.setBit(f.m.pins.machineOn, false)
	f.eventually("machine off", func() bool { return !f.bit("machine-is-on") })
	f.consistently("picker keeps holding", func() bool { return f.bit("picker.0.close") })

	// And manual picker control still works with the machine off.
	f.setBit(f.m.pins.pickers[0].manualOpen, true)
	f.eventually("picker opened with the machine off", func() bool { return !f.bit("picker.0.close") })
}

// The home pin runs the §6.3 sequence: free mode, home everything, coord mode.
func TestHomeSequence(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	// Homing needs free mode; put motion in coord first so the switch is not a
	// no-op (a fresh enable already leaves motmod in free).
	f.mot.setMotionState(motstat.MOTION_COORD)
	f.mot.resetCalls()

	f.setBit(f.m.pins.home, true)
	f.eventually("homed", func() bool { return f.bit("homed") })
	// The homed pin is published one cycle before the mode switch back to
	// coord is commanded, so wait for the call rather than racing that gap.
	f.eventually("SetCoord after homing", func() bool { return f.mot.called("SetCoord") })

	if !f.mot.called("SetFree") || !f.mot.called("JointHome") {
		t.Errorf("home sequence calls = %v, want SetFree and JointHome", f.mot.callList())
	}
	var homeCmds []int32
	f.mot.locked(func() { homeCmds = append(homeCmds, f.mot.homeCmds...) })
	if len(homeCmds) != 1 || homeCmds[0] != -1 {
		t.Errorf("home commands = %v, want a single home-all (-1)", homeCmds)
	}
	// Level, not edge: holding the pin high must not re-home every cycle.
	f.consistently("no repeated homing", func() bool { return f.mot.callCount("JointHome") == 1 })
}

// A HOME_SEQUENCE group handover — a short window in which no joint reports
// Homing although the sequence is still running — must not be mistaken for a
// finished sequence: the "stopped homing" observation has to hold for
// homingSettle before it counts (a spurious HOMING_FAILED here faulted a
// perfectly healthy multi-group homing).
func TestHomeSurvivesSequenceGroupHandover(t *testing.T) {
	f := newMachineFixture(t)
	f.mot.setHomingCycles(60)
	f.mot.setHomingGap(30, 3) // a few cycles, far shorter than the settle window
	f.machineOn()

	f.setBit(f.m.pins.home, true)
	f.eventually("homed through the group handover", func() bool { return f.bit("homed") })
	if f.bit("error") {
		t.Errorf("error latched during a homing group handover (error-id %v)", f.get("error-id"))
	}
}

// TestHomeAgainUnhomesFirst (D58): a home request on a machine that is homed
// already homes it again. The joints are unhomed first: motmod unhomes each
// only when its sequence step starts, so a status with every joint homed is
// both what stands before the command and what shows between two steps, and
// neither is the end.
func TestHomeAgainUnhomesFirst(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.setBit(f.m.pins.home, true)
	f.eventually("homed", func() bool { return f.bit("homed") })
	f.setBit(f.m.pins.home, false)
	f.sampled()

	f.mot.setHomingCycles(200)
	f.setBit(f.m.pins.home, true)
	// homed reads true before the request and at its end; the drop between
	// is a transient a poll can miss. The call log only grows: coord mode
	// commanded after the second JointHome is runHoming's last step, taken
	// only on success.
	f.eventually("the second home back in coord mode", func() bool {
		f.mot.mu.Lock()
		defer f.mot.mu.Unlock()
		homes := 0
		for _, c := range f.mot.calls {
			switch {
			case c == "JointHome":
				homes++
			case c == "SetCoord" && homes == 2:
				return true
			}
		}
		return false
	})
	f.eventually("homed again", func() bool { return f.bit("homed") })
	if f.bit("error") {
		t.Errorf("error latched by the second home (error-id %v)", f.get("error-id"))
	}
	f.mot.mu.Lock()
	defer f.mot.mu.Unlock()
	homes, unhomedBefore := 0, false
	for i, c := range f.mot.calls {
		if c != "JointHome" {
			continue
		}
		homes++
		if homes == 2 {
			for _, b := range f.mot.calls[:i] {
				unhomedBefore = unhomedBefore || b == "JointUnhome"
			}
		}
	}
	if homes != 2 || !unhomedBefore {
		t.Errorf("home commands = %d, unhome before the second = %v (calls %v)", homes, unhomedBefore, f.mot.calls)
	}
}

// A home that never completes ends as HOMING_FAILED rather than as a machine
// that quietly waits forever, and error-reset clears the latch.
func TestHomeTimeoutAndErrorReset(t *testing.T) {
	f := newMachineFixtureWith(t, func(cfg *Config) { cfg.HomeTimeout = 0.05 })
	// Homing that runs "forever": more cycles than the timeout allows.
	f.mot.setHomingCycles(1 << 30)
	f.machineOn()

	f.setBit(f.m.pins.home, true)
	f.eventually("HOMING_FAILED", func() bool { return f.get("error-id") == float64(errHomingFailed) })
	if !f.bit("error") {
		t.Error("error flag not set alongside error-id")
	}
	// The homing is aborted with the wait (D57): left running, a drive that
	// finished later would start the sequence's next joints with no command.
	f.eventually("the abort behind the home command", func() bool {
		f.mot.mu.Lock()
		defer f.mot.mu.Unlock()
		homed := false
		for _, c := range f.mot.calls {
			switch {
			case c == "JointHome":
				homed = true
			case c == "Abort" && homed:
				return true
			}
		}
		return false
	})

	f.setBit(f.m.pins.errorReset, true)
	f.eventually("error cleared", func() bool { return !f.bit("error") && f.get("error-id") == 0 })
}

// Homing with the machine off is MACHINE_OFF, not a silent no-op.
func TestHomeRequiresMachineOn(t *testing.T) {
	f := newMachineFixture(t)
	f.setBit(f.m.pins.home, true)
	f.eventually("MACHINE_OFF", func() bool { return f.get("error-id") == float64(errMachineOff) })
}

// Withdrawing machine-on while the enable is still waiting for motion to
// confirm must cancel the enable: no machine-is-on pulse against the withdrawn
// request, and no latched fault — the PLC changed its mind, nothing failed.
func TestEnableCancelledByMachineOnDrop(t *testing.T) {
	// Motion never confirms, so the enable keeps waiting until the request is
	// withdrawn. The wait must outlive any scheduling hiccup (race-detector
	// runs slow the goroutines), or the timeout fault would race the
	// cancellation this test is about. Both set before the loop starts.
	f := newMachineFixtureOpts(t, fixtureOpts{prep: func(_ *testing.T, m *pnptaskModule) {
		m.timing.motionEnable = 10 * time.Second
		m.mc.(*fakeMotion).refuseEnable = true
	}})

	f.setBit(f.m.pins.machineOn, true)
	f.eventually("Enable commanded", func() bool { return f.mot.called("Enable") })
	f.setBit(f.m.pins.machineOn, false)

	f.eventually("Disable commanded", func() bool { return f.mot.called("Disable") })
	f.consistently("stays off with no fault", func() bool {
		return !f.bit("machine-is-on") && !f.bit("error")
	})
}

// One-shot inputs held high when the loop starts are stale levels, not fresh
// requests: home, error-reset and the manual picker pins must not fire on the
// first cycle. machine-on is the deliberate exception — held high across a
// restart it re-enables the machine (D26).
func TestHeldInputsAtStartupAreNotEdges(t *testing.T) {
	setupPaths(t)
	name := testInstanceName(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, name)
	mot := newFakeMotion(m.cfg.NumJoints)
	m.mc, m.ms = mot, mot

	// The PLC's latched state from before the restart: everything high.
	m.pins.machineOn.Set(true)
	m.pins.home.Set(true)
	m.pins.autoEnable.Set(false)
	m.pins.pickers[0].manualClose.Set(true)

	ls := driveRT(t, m)
	if err := m.startControl(); err != nil {
		t.Fatalf("startControl: %v", err)
	}
	t.Cleanup(m.Stop)
	ls.started(m)
	f := &machineFixture{t: t, m: m, mot: mot, name: name, ls: ls}

	// machine-on's boot edge is wanted...
	f.eventually("machine on from the held level", func() bool { return f.bit("machine-is-on") })
	// ...but the one-shot requests are not.
	f.consistently("no homing and no picker close from stale levels", func() bool {
		return f.mot.callCount("JointHome") == 0 && !f.bit("picker.0.close")
	})

	// A real edge after startup still works.
	f.pulse(f.m.pins.home)
	f.eventually("homed on a fresh edge", func() bool { return f.bit("homed") })
}

// A transient status-read failure — an expected split read — must not glitch
// state derived from the snapshot: the homed pin stays high and a running jog
// is not aborted and re-issued.
func TestStatusGlitchDoesNotDisturbHomedOrJog(t *testing.T) {
	f := newMachineFixture(t)
	f.homed()
	f.setBit(f.m.pins.autoEnable, false)
	f.setFloat(f.m.pins.jogSpeed, 100)
	f.setBit(f.m.pins.jog[0].pos, true)
	f.eventually("jog started", func() bool { return f.mot.callCount("JogCont") == 1 })

	// A glitch well inside the staleness tolerance: half of it, in servo
	// cycles (1 ms each), however late this goroutine gets to run.
	f.mot.glitch(fmt.Errorf("split read"), int(statusStale/2/time.Millisecond))
	f.eventually("the glitch over", f.mot.glitchOver)

	f.consistently("jog undisturbed and homed held", func() bool {
		return f.mot.callCount("JogAbort") == 0 && f.bit("homed")
	})
}

// Jog: manual mode only, clamped to the axis maximum, one JogCont per press and
// one JogAbort per release.
func TestJog(t *testing.T) {
	f := newMachineFixture(t)
	f.homed()
	f.setBit(f.m.pins.autoEnable, false)
	f.setFloat(f.m.pins.jogSpeed, 200)
	f.mot.resetCalls()

	f.setBit(f.m.pins.jog[0].pos, true)
	f.eventually("jog started", func() bool { return f.mot.callCount("JogCont") == 1 })
	j, _ := f.mot.lastJog()
	if j.axis != 0 || j.vel != 200 {
		t.Errorf("jog = axis %d at %g, want axis 0 at 200", j.axis, j.vel)
	}
	f.consistently("one jog command per press", func() bool { return f.mot.callCount("JogCont") == 1 })

	f.setBit(f.m.pins.jog[0].pos, false)
	f.eventually("jog stopped", func() bool { return f.mot.callCount("JogAbort") >= 1 })

	// Negative direction, and the clamp: axis Y tops out at 500.
	f.setFloat(f.m.pins.jogSpeed, 900)
	f.setBit(f.m.pins.jog[1].neg, true)
	f.eventually("y jog", func() bool {
		j, ok := f.mot.lastJog()
		return ok && !j.stop && j.axis == 1
	})
	j, _ = f.mot.lastJog()
	if j.vel != -500 {
		t.Errorf("jog velocity = %g, want -500 (clamped to [AXIS_Y]MAX_VELOCITY, negative)", j.vel)
	}
}

// The jog pins are ignored in auto mode and while unhomed (D18), and a jog
// running when auto mode returns is stopped.
func TestJogGates(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.setBit(f.m.pins.autoEnable, false)
	f.setFloat(f.m.pins.jogSpeed, 100)

	f.setBit(f.m.pins.jog[0].pos, true)
	f.consistently("no jog while unhomed", func() bool { return f.mot.callCount("JogCont") == 0 })
	f.setBit(f.m.pins.jog[0].pos, false)

	f.homed()
	f.setBit(f.m.pins.autoEnable, true)
	// Give the mode switch a cycle before the jog pin goes high: writing both
	// between two reads of one sample would have the loop act on a manual-mode
	// jog request it is about to be told to ignore, which is this test's own
	// race, not the module's.
	f.sampled()
	f.setBit(f.m.pins.jog[0].pos, true)
	f.consistently("no jog in auto mode", func() bool { return f.mot.callCount("JogCont") == 0 })

	// Back to manual: it jogs, and switching to auto stops it.
	f.setBit(f.m.pins.autoEnable, false)
	f.eventually("jog started", func() bool { return f.mot.callCount("JogCont") == 1 })
	f.setBit(f.m.pins.autoEnable, true)
	f.eventually("jog aborted by leaving manual mode", func() bool { return f.mot.callCount("JogAbort") >= 1 })
}

// Both jog pins high at once is a contradictory request — a miswired panel —
// and must not pick a direction.
func TestJogBothDirections(t *testing.T) {
	f := newMachineFixture(t)
	f.homed()
	f.setBit(f.m.pins.autoEnable, false)
	f.setFloat(f.m.pins.jogSpeed, 100)

	f.setBit(f.m.pins.jog[0].pos, true)
	f.setBit(f.m.pins.jog[0].neg, true)
	f.consistently("no jog with both pins high", func() bool { return f.mot.callCount("JogCont") == 0 })
}

// Manual picker control is edge-triggered and confined to manual mode.
func TestManualPickers(t *testing.T) {
	f := newMachineFixture(t, "pickers=2")
	f.setBit(f.m.pins.autoEnable, true)
	f.setBit(f.m.pins.pickers[1].manualClose, true)
	f.consistently("ignored in auto mode", func() bool { return !f.bit("picker.1.close") })

	f.setBit(f.m.pins.autoEnable, false)
	// The pin is still high — but the edge happened in auto mode, so nothing
	// moves until it is pressed again.
	f.pulse(f.m.pins.pickers[1].manualClose)
	f.eventually("closed", func() bool { return f.bit("picker.1.close") })

	f.setBit(f.m.pins.pickers[1].manualOpen, true)
	f.eventually("opened", func() bool { return !f.bit("picker.1.close") })
}

// A motion controller that stops answering has to surface as MOTION_ERROR and
// drop machine-is-on, not as a machine that looks fine and never moves.
func TestMotionCommLoss(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()

	f.mot.setStatusErr(fmt.Errorf("motion gone"))

	f.eventually("MOTION_ERROR", func() bool { return f.get("error-id") == float64(errMotionError) })
	if f.bit("machine-is-on") {
		t.Error("machine-is-on still set after losing the motion controller")
	}
}

// TestWaitUntilJudgesTheSampleNotTheClock: a wait times out only when a
// sample taken after its deadline still lacks the feedback. The loop stalling
// between reading a sample and judging it — a GC pause, a loaded host — used
// to fault feedback that had arrived in time: the stale sample said "not yet",
// the clock said "too late", and nobody looked again. cond stands in for the
// stall here: its first call sleeps past the deadline and answers for the
// sample taken before it.
func TestWaitUntilJudgesTheSampleNotTheClock(t *testing.T) {
	setupPaths(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, testInstanceName(t))
	mot := newFakeMotion(m.cfg.NumJoints)
	m.mc, m.ms = mot, mot

	m.rt.runRT = m.rt.invoke // the loop is the servo thread here
	m.rt.invoke()
	c := newControl(m)
	c.seenChange = m.rt.bell.Change()
	c.sample()

	const timeout = 10 * time.Millisecond
	calls := 0
	err := c.waitUntil(errMotionError, timeout, "the feedback", func() bool {
		calls++
		if calls == 1 {
			time.Sleep(2 * timeout)
			return false
		}
		return true
	})
	if err != nil {
		t.Fatalf("waitUntil faulted feedback the next sample showed: %v", err)
	}
	if calls < 2 {
		t.Fatalf("cond ran %d times, want the fresh sample looked at", calls)
	}
}

// ensureHomed is what the job engine will call at the start of a job: it homes
// when AUTOHOME allows it and refuses with NOT_HOMED when it does not. It runs
// here without the loop goroutine — the job engine will call it from inside
// that goroutine, so a direct call is the same sequence, minus the race a test
// would otherwise introduce by poking a running loop's state.
func TestEnsureHomed(t *testing.T) {
	setupPaths(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, testInstanceName(t))
	mot := newFakeMotion(m.cfg.NumJoints)
	m.mc, m.ms = mot, mot

	// machine-on high: every wait inside the sequence aborts on a machine that
	// is off, and this fixture drives the pins directly rather than through the
	// enable sequence.
	m.pins.machineOn.Set(true)

	runByHand(m)
	c := newControl(m)
	c.seenChange = m.rt.bell.Change()
	c.sample()

	// AUTOHOME off: a refusal the job engine turns into an error-id, not a
	// machine that homes itself because it felt like it.
	m.cfg.AutoHome = false
	err := c.ensureHomed()
	var fault *pnpFault
	if !errors.As(err, &fault) || fault.id != errNotHomed {
		t.Fatalf("ensureHomed with AUTOHOME off = %v, want NOT_HOMED", err)
	}

	// AUTOHOME on, machine enabled: it homes.
	m.cfg.AutoHome = true
	c.enabled = true
	mot.st.Enabled = 1
	if err := c.ensureHomed(); err != nil {
		t.Fatalf("ensureHomed: %v", err)
	}
	if !mot.called("JointHome") {
		t.Errorf("ensureHomed did not home: %v", mot.callList())
	}

	// Already homed: nothing is commanded a second time.
	mot.resetCalls()
	if err := c.ensureHomed(); err != nil {
		t.Fatalf("ensureHomed (already homed): %v", err)
	}
	if len(mot.callList()) != 0 {
		t.Errorf("ensureHomed re-homed an already homed machine: %v", mot.callList())
	}
}

// setSelfDisabled simulates motion tripping on its own — a following error, an
// amp fault, a hard limit: status reports disabled without this module having
// commanded it.
func (f *fakeMotion) setSelfDisabled() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st.Enabled = 0
	f.st.MotionState = motstat.MOTION_DISABLED
}

// TestMotionSelfDisableDetected: motion disabling itself while the machine is
// on must drop machine-is-on (the pin the PLC interlocks on) and latch
// MOTION_ERROR now — not whenever the next command happens to be refused.
// machine-on then has to be cycled, exactly like after an estop.
func TestMotionSelfDisableDetected(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()

	f.mot.setSelfDisabled()
	f.eventually("machine-is-on to drop", func() bool { return !f.bit("machine-is-on") })
	f.eventually("MOTION_ERROR to latch", func() bool {
		return f.bit("error") && errorID(f.get("error-id")) == errMotionError
	})

	// The machine-on level is still high from before the trip; that is not a
	// request to start moving again.
	f.consistently("the stale level must not re-enable", func() bool {
		return !f.bit("machine-is-on")
	})

	// Cycling machine-on is.
	f.setBit(f.m.pins.machineOn, false)
	f.sampled()
	f.setBit(f.m.pins.machineOn, true)
	f.eventually("the machine back on after the cycle", func() bool { return f.bit("machine-is-on") })
}

// TestCommOutageDropsLatchedPresses: an operator press made while the motion
// controller is unreachable must not fire when comm recovers — the machine
// looked dead when the button was pushed, and a gripper snapping shut minutes
// later is the same surprise the estop teardown already rules out.
func TestCommOutageDropsLatchedPresses(t *testing.T) {
	f := newMachineFixture(t)
	// Manual mode (auto-enable unwired reads low); manual picker control works
	// with the machine off, which is exactly what makes a press during an
	// outage plausible.
	f.mot.setStatusErr(errors.New("rt side gone"))
	f.eventually("the outage to be declared", func() bool {
		return f.bit("error") && errorID(f.get("error-id")) == errMotionError
	})

	f.press(f.m.pins.pickers[0].manualClose)

	f.mot.setStatusErr(nil)
	f.consistently("the stale press must not fire on recovery", func() bool {
		return !f.bit("picker.0.close")
	})

	// A fresh press after recovery works: the outage dropped the press, not the
	// control.
	f.press(f.m.pins.pickers[0].manualClose)
	f.eventually("a fresh press to close the picker", func() bool { return f.bit("picker.0.close") })
}

// TestCheckTargetInLimits: a target outside the pushed axis position limits is
// refused before dispatch with a fault that names the axis — motion would
// reject the command anyway, but only with a bare command status.
func TestCheckTargetInLimits(t *testing.T) {
	limits := &motsetup.Result{}
	limits.AxisMinPos = [motsetup.MaxAxes]float64{0, -10, 0}
	limits.AxisMaxPos = [motsetup.MaxAxes]float64{600, 500, 80}
	c := &control{m: &pnptaskModule{limits: limits}}

	if err := c.checkTargetInLimits(motctl.Pose{X: 300, Y: -10, Z: 80}); err != nil {
		t.Fatalf("an in-limit target was refused: %v", err)
	}
	cases := []struct {
		pose   motctl.Pose
		letter string
	}{
		{motctl.Pose{X: -40, Y: 100, Z: 30}, "X"},
		{motctl.Pose{X: 300, Y: 520, Z: 30}, "Y"},
		{motctl.Pose{X: 300, Y: 100, Z: -5}, "Z"},
	}
	for _, tc := range cases {
		err := c.checkTargetInLimits(tc.pose)
		if err == nil {
			t.Fatalf("target %+v passed the limit check", tc.pose)
		}
		var pf *pnpFault
		if !errors.As(err, &pf) || pf.id != errMotionError {
			t.Fatalf("target %+v: fault = %v, want MOTION_ERROR", tc.pose, err)
		}
		if !strings.Contains(pf.msg, tc.letter+" = ") {
			t.Errorf("target %+v: message %q does not name axis %s", tc.pose, pf.msg, tc.letter)
		}
	}
}

// TestCheckMoveInLimits: a head left just outside a limit (homing to the drive
// origin, a jog) is not refused the move away from there. A target outside a
// limit passes only on an axis where the head already stands at least as far
// out -- holding that axis or coming back in -- and is refused as soon as it
// goes further out, or leaves the limits from inside.
func TestCheckMoveInLimits(t *testing.T) {
	limits := &motsetup.Result{}
	limits.AxisMinPos = [motsetup.MaxAxes]float64{0, -10, 0}
	limits.AxisMaxPos = [motsetup.MaxAxes]float64{600, 500, 80}
	c := &control{m: &pnptaskModule{limits: limits}}

	out := motctl.Pose{X: 300, Y: -10.06, Z: 30} // 0.06 below Y's minimum
	for _, tc := range []struct {
		to   motctl.Pose
		what string
	}{
		{motctl.Pose{X: 300, Y: 100, Z: 30}, "back inside"},
		{motctl.Pose{X: 300, Y: -10.06, Z: 80}, "Y held, a Z stroke"},
		{motctl.Pose{X: 500, Y: -10.06, Z: 30}, "Y held, X travel"},
		{motctl.Pose{X: 300, Y: -10.03, Z: 30}, "Y partly back"},
	} {
		if err := c.checkMoveInLimits(out, tc.to); err != nil {
			t.Errorf("%s: refused: %v", tc.what, err)
		}
	}
	for _, tc := range []struct {
		from, to motctl.Pose
		what     string
	}{
		{out, motctl.Pose{X: 300, Y: -11, Z: 30}, "further out"},
		{out, motctl.Pose{X: 300, Y: -10.06, Z: 90}, "Y held, Z out"},
		{motctl.Pose{X: 300, Y: 100, Z: 30}, motctl.Pose{X: 300, Y: -10.06, Z: 30}, "from inside to outside"},
	} {
		err := c.checkMoveInLimits(tc.from, tc.to)
		var pf *pnpFault
		if !errors.As(err, &pf) || pf.id != errMotionError {
			t.Errorf("%s: fault = %v, want MOTION_ERROR", tc.what, err)
		}
	}
}

// TestModuleStopDisablesMotion pins what a shutdown owes the drives. park()
// runs when the control loop leaves and before Stop() returns (run defers the
// done close, so shutdown's join cannot beat it), and it aborts and disables
// motion.
//
// This is the same guarantee milltask makes in its own Stop, and it is the
// reason the fieldbus driver's late-stop can take the bus down safely: joints
// left enabled into that window are joints motion keeps policing while their
// feedback has stopped arriving, which ends a clean shutdown in "joint N
// following error".
func TestModuleStopDisablesMotion(t *testing.T) {
	f := newMachineFixture(t)
	f.machineOn()
	f.mot.resetCalls()

	// Stop returns with the loop's last commit on the pins: on a runtime
	// unload the cycle function is removed right after it.
	f.m.Stop()

	if !f.mot.called("Abort") || !f.mot.called("Disable") {
		t.Errorf("Stop did not abort and disable motion: %v", f.mot.callList())
	}
	if f.bit("machine-is-on") {
		t.Error("machine-is-on is still set after Stop")
	}
}

// TestDeadzoneFreePins: one pin per drawing saying whether the machine point is
// clear of that scene's zones.
//
// The planner answers where the head may be SENT; nothing retracts a head that
// is already inside a zone, and a fixture that closes into one — a sphere, a
// door, a press — has to know the portal has left first. Published per drawing,
// so a scene that is about to become the active one can be asked about before
// it is selected.
//
// These pins are the module's only ones written from the servo cycle rather
// than from the control loop, so the test drives that function directly (via
// dztest) instead of waiting on the loop: what it asserts is the C predicate
// and the pins it publishes on, which is where the answer now comes from.
func TestDeadzoneFreePins(t *testing.T) {
	// Scene 0 puts a zone over proc station 20 at (300,200); scene 1 is clear.
	// No control loop: the test is the only one running the check, so a pin
	// read after cycle() is the answer of that cycle, and the fake motmod the
	// check reads is never freed under a running cycle.
	setupPathsWith(t, map[string]string{zonesA: fixtureBlock, zonesB: fixtureClear})
	name := testInstanceName(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, name)
	f := &machineFixture{t: t, m: m, name: name}
	if n := len(f.m.pins.deadzoneFree); n != 2 {
		t.Fatalf("%d dead-zone pins for 2 DEADZONE_FILEs", n)
	}

	mot := dztest.NewFakeMot()
	f.m.deadzone.setMot(mot.Ptr())
	t.Cleanup(func() {
		f.m.deadzone.setMot(nil)
		mot.Free()
	})

	cycle := func() { dztest.Invoke(f.m.deadzone.blk, int64(time.Millisecond)) }

	// Before any cycle the pins are at their zero value, which is "not clear" —
	// the conservative direction, and the one a configuration that never addf's
	// the function is left in.
	if f.bit("deadzone.0.free") || f.bit("deadzone.1.free") {
		t.Error("a dead-zone pin reads clear before the check has ever run")
	}

	mot.Set(300, 200, true)
	cycle()
	if f.bit("deadzone.0.free") || !f.bit("deadzone.1.free") {
		t.Errorf("at (300,200): deadzone.0.free = %v, deadzone.1.free = %v; want false, true",
			f.bit("deadzone.0.free"), f.bit("deadzone.1.free"))
	}

	mot.Set(100, 100, true)
	cycle()
	if !f.bit("deadzone.0.free") || !f.bit("deadzone.1.free") {
		t.Errorf("at (100,100): deadzone.0.free = %v, deadzone.1.free = %v; want both true",
			f.bit("deadzone.0.free"), f.bit("deadzone.1.free"))
	}

	// The clearance band reads CLEAR. zones_blocked draws its zone at x=280..320
	// and CLEARANCE is 10, so x=275 is outside the drawing and inside the offset
	// ring — and the offset ring is what the route runs tangent to, its vertices
	// being the graph's nodes. Testing against it would put the reported
	// boundary on top of the commanded path, so a leg that hugs a zone chatters
	// "inside/outside" at the servo rate and every consumer sees the head leave
	// and re-enter several times a pass. This pin answers the physical question,
	// and the drawn outline is where the machine physically is or is not (D28).
	//
	// The wait-point machinery still uses the offset zone, deliberately (D29):
	// that one is about where a route may cross, not about where the head is.
	mot.Set(275, 200, true)
	cycle()
	if !f.bit("deadzone.0.free") {
		t.Error("at (275,200), in the clearance band: deadzone.0.free = false; " +
			"the pin must answer the drawn zone, not the planner's margin")
	}

	// carte_pos_fb_ok is the interlock's fail-safe: an invalid feedback (joints
	// not all homed) means the position is meaningless, and a meaningless
	// position must read as "the head might be in there" — not as the last
	// clear answer, which is what a naive implementation would leave standing.
	mot.Set(100, 100, false)
	cycle()
	if f.bit("deadzone.0.free") || f.bit("deadzone.1.free") {
		t.Error("an invalid carte_pos_fb still reads clear; the interlock must fail towards not-clear")
	}

	// The same applies before Start has resolved motmod at all.
	f.m.deadzone.setMot(nil)
	cycle()
	if f.bit("deadzone.0.free") || f.bit("deadzone.1.free") {
		t.Error("a dead-zone pin reads clear with no motion provider resolved")
	}
}

// TestLoopSleepsUntilAChange (PNPTASK_RT_BOUNDARY.md §6.1): with the cycle
// function on its own thread the loop sleeps while nothing it acts on
// changes -- waking only for its idle wake -- and wakes for an input change
// in the cycle that sees it.
//
// The test is the servo thread, one cycle at a time, and waits after every
// ring until the loop is back on the doorbell (beforeWait): what is counted is
// rings and wakes per servo cycle, the same on every run.
func TestLoopSleepsUntilAChange(t *testing.T) {
	asleep := make(chan struct{})
	f := newMachineFixtureOpts(t, fixtureOpts{servo: true, prep: func(_ *testing.T, m *pnptaskModule) {
		m.rt.beforeWait = func() {
			select { // m.ctl is set before the loop goroutine starts
			case asleep <- struct{}{}:
			case <-m.ctl.stop:
			}
		}
	}})
	sleeping := func() {
		t.Helper()
		select {
		case <-asleep:
		case <-time.After(lockstepHang):
			t.Fatal("the loop never went back to sleep on the doorbell")
		}
	}
	bell := f.m.rt.bell
	// cycle runs one servo cycle and, if it rang, waits for the loop to act
	// on it and sleep again. It reports whether it rang.
	cycle := func() bool {
		t.Helper()
		ch := bell.Change()
		f.invoke(1)
		if bell.Change() == ch {
			return false
		}
		sleeping()
		return true
	}
	sleeping()

	// Nothing changes for 350 cycles: the function rings only for the idle
	// wake, every idleWake of servo time, and the loop wakes once per ring.
	const quiet = 350
	w0, rings := f.m.wakes.Load(), uint32(0)
	for i := 0; i < quiet; i++ {
		if cycle() {
			rings++
		}
	}
	if want := uint32(quiet/(idleWake/time.Millisecond)) + 1; rings > want {
		t.Errorf("%d rings in %d cycles with nothing changing, want the idle wake's only (at most %d)", rings, quiet, want)
	}
	if wakes := f.m.wakes.Load() - w0; wakes != rings {
		t.Errorf("%d wakes for %d rings, want one per ring", wakes, rings)
	}

	// An input changes: the cycle that sees it rings, and the loop wakes for
	// it with no further cycle.
	w0 = f.m.wakes.Load()
	f.setBit(f.m.pins.waitAbort, true)
	if !cycle() {
		t.Fatal("the cycle that saw the input change did not ring")
	}
	if wakes := f.m.wakes.Load() - w0; wakes != 1 {
		t.Errorf("%d wakes for the input change, want 1", wakes)
	}
}

// TestStatusNotStaleAfterABusyLoop: the loop can be busy for a while between
// two status reads -- a smoothed leg's dispatch holds it for a servo cycle per
// segment -- and the first read after that is routinely refused (a frame from
// the cycle of the last motion command). That one read must not make the
// snapshot stale: on the machine (2026-11-09) it dropped homed for a wake, the
// camera station faulted "portal not homed" and automatic went off. Staleness
// counts from the first failed read; failures that persist still count.
func TestStatusNotStaleAfterABusyLoop(t *testing.T) {
	setupPaths(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, testInstanceName(t))
	mot := newFakeMotion(m.cfg.NumJoints)
	m.mc, m.ms = mot, mot
	m.rt.runRT = m.rt.invoke
	m.rt.invoke()
	c := newControl(m)
	c.sample()
	if !c.statusOK {
		t.Fatal("not OK after a good read")
	}

	// The loop is busy for half a second of servo time, then its first read
	// is refused.
	for i := 0; i < 500; i++ {
		m.rt.invoke()
	}
	mot.setStatusErr(errStaleStatus)
	c.sample()
	if !c.statusOK {
		t.Errorf("one refused read after a busy loop made the status stale (age %v)", c.statusAge())
	}

	// Failing on for longer than statusStale: stale.
	for i := 0; i < 150; i++ {
		m.rt.invoke()
	}
	c.sample()
	if c.statusOK {
		t.Errorf("reads failing for %v still count as OK", c.statusAge())
	}
	mot.setStatusErr(nil)
	c.sample()
	if !c.statusOK || c.statusAge() != 0 {
		t.Errorf("a good read: OK=%v age=%v, want OK and 0", c.statusOK, c.statusAge())
	}
}

// loopByHand is a control loop driven by the test, with the cycle function
// run by the loop's own waits one servo cycle at a time and ringing as on the
// machine (no wakeEveryCycle): what a wait asked for is what ends it. A wait
// nothing ends closes the loop's stop after limit cycles, so the tick reports
// false instead of hanging the test.
func loopByHand(t *testing.T, limit int) (*pnptaskModule, *control, *fakeMotion) {
	t.Helper()
	setupPaths(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, testInstanceName(t))
	mot := newFakeMotion(m.cfg.NumJoints)
	m.ms = mot
	m.mc = committedMotion{motionControl: mot, rt: m.rt}

	m.rt.invoke()
	c := newControl(m)
	n := 0
	m.rt.runRT = func() {
		if n++; n == limit {
			close(c.stop)
		}
		m.rt.invoke()
	}
	c.primeEdges()
	c.sample()
	return m, c, mot
}

// TestDeadlineAlreadyDueRings: a wait whose deadline is the servo time the
// last wait ended on -- a settle of whole milliseconds ends exactly on its
// deadline, and a dwell of 0 then asks for that same time -- ends in the next
// cycle. The cycle function rings once per wake time; sent the same one again,
// with the idle wake displaced by it, nothing rang.
func TestDeadlineAlreadyDueRings(t *testing.T) {
	_, c, _ := loopByHand(t, 1000)

	deadline := c.now + 3*time.Millisecond
	c.wakeBy(deadline)
	if !c.tick() || c.now != deadline {
		t.Fatalf("the first wait ended at %v, want its deadline %v", c.now, deadline)
	}
	c.wakeBy(c.now)
	if !c.tick() {
		t.Fatal("a wait for a deadline already due never ended")
	}
	if c.now != deadline+time.Millisecond {
		t.Errorf("the wait ended at %v, want the next cycle (%v)", c.now, deadline+time.Millisecond)
	}
}

// TestGripSettleCountsFromThePin: a grip settle counts from the cycle
// function's run that put the close command on its pin, not from the frame the
// loop wrote it after. A loop late with its commit -- a loaded host -- takes
// nothing off the gripper's settle time, and the settle is over on the first
// frame that is that far past the run: with a settle time of 0 the very next
// one, since the run that writes the command sampled its inputs before.
func TestGripSettleCountsFromThePin(t *testing.T) {
	for _, settle := range []time.Duration{0, 10 * time.Millisecond} {
		t.Run(settle.String(), func(t *testing.T) {
			m, c, _ := loopByHand(t, 1000)
			if !c.tick() {
				t.Fatal("the first wait did not end")
			}
			inner, applied := m.rt.runRT, uint32(0)
			m.rt.runRT = func() {
				inner()
				if applied == 0 && m.pins.pickers[0].close.pin.Get() {
					applied = m.rt.bell.Cycle()
				}
			}
			// The loop is late: the servo thread runs on while it works on
			// the frame it read.
			for range 5 {
				m.rt.invoke()
			}
			m.pins.pickers[0].close.Set(true)
			if err := c.awaitGrip(0, settle, nil, 0, ""); err != nil {
				t.Fatalf("awaitGrip: %v", err)
			}
			want := uint32(max(settle/time.Millisecond, 1))
			if got := uint32(m.rt.in.cycle) - applied; applied == 0 || got != want {
				t.Errorf("the settle ended %d cycles after the close reached its pin (cycle %d), want %d",
					got, applied, want)
			}
		})
	}
}

// TestGripWaitFailsAfterTheSettleFromThePin: a wait for the gripper's answer
// that does not come fails once the settle time has passed since the command
// reached its pin, not since the frame the loop wrote it after.
func TestGripWaitFailsAfterTheSettleFromThePin(t *testing.T) {
	m, c, _ := loopByHand(t, 1000)
	m.pins.pickers[0].close.Set(true)
	if !c.tick() {
		t.Fatal("the first wait did not end")
	}
	inner, applied := m.rt.runRT, uint32(0)
	m.rt.runRT = func() {
		inner()
		if applied == 0 && !m.pins.pickers[0].close.pin.Get() {
			applied = m.rt.bell.Cycle()
		}
	}
	for range 5 {
		m.rt.invoke()
	}
	m.pins.pickers[0].close.Set(false)
	settle := 10 * time.Millisecond
	err := c.awaitGrip(0, settle, func() bool { return false }, errPickerOpenFail, "picker 0 to open")
	if fe, ok := err.(*pnpFault); !ok || fe.id != errPickerOpenFail {
		t.Fatalf("awaitGrip: %v, want PICKER_OPEN_FAILED", err)
	}
	if got := uint32(m.rt.in.cycle) - applied; applied == 0 || got != uint32(settle/time.Millisecond) {
		t.Errorf("the wait failed %d cycles after the open reached its pin (cycle %d), want %d",
			got, applied, settle/time.Millisecond)
	}
}

// TestGripWaitOnAStandingLevel: a wait for the gripper's answer to a level
// that has stood on the pin for long -- an open after the estop dropped the
// close, with the air only now back -- still gives the gripper the settle time
// from the call: a standing level says nothing about where the jaws are.
func TestGripWaitOnAStandingLevel(t *testing.T) {
	m, c, _ := loopByHand(t, 1000)
	for range 50 {
		m.rt.invoke()
	}
	if !c.tick() {
		t.Fatal("the first wait did not end")
	}
	if m.rt.in.close[0].level != 0 {
		t.Fatal("picker 0's close is not low")
	}
	start, settle := c.now, 10*time.Millisecond
	m.pins.pickers[0].close.Set(false)
	err := c.awaitGrip(0, settle, func() bool { return false }, errPickerOpenFail, "picker 0 to open")
	if fe, ok := err.(*pnpFault); !ok || fe.id != errPickerOpenFail {
		t.Fatalf("awaitGrip: %v, want PICKER_OPEN_FAILED", err)
	}
	if c.now != start+settle {
		t.Errorf("the wait failed at %v, %v after the call; want the settle time %v", c.now, c.now-start, settle)
	}
}

// TestRestoredHeldCheckCountsFromThePin: the check of a restored held record
// reads the gripper's answer to the re-driven close no earlier than the pick
// settle time after that close reached its pin, however late the loop's
// commit of it was.
func TestRestoredHeldCheckCountsFromThePin(t *testing.T) {
	m, c, _ := loopByHand(t, 1000)
	m.pins.pickSettleTime.Set(0.01)
	m.world.held[0] = heldMaterial{present: true, station: 10}
	m.world.restoredHeld[0] = true
	m.pins.pickers[0].close.Set(true)
	c.heldVerify = c.now + settleTime(m.pins.pickSettleTime.Get())
	// The loop is late with the commit.
	for range 5 {
		m.rt.invoke()
	}
	for !c.heldVerifyReady() {
		if !c.tick() {
			t.Fatal("the check never became due")
		}
	}
	cl := m.rt.in.close[0]
	if cl.level == 0 {
		t.Fatal("judged before the close reached its pin")
	}
	if want := time.Duration(cl.since_ns) + 10*time.Millisecond; c.now != want {
		t.Errorf("due at %v, want the settle time after the pin (%v)", c.now, want)
	}
}

// TestSelfDisableDebounceStaysArmed: the debounce's end is asked for at every
// wake while it is pending, so a wake for something else in between does not
// leave it to the idle wake.
func TestSelfDisableDebounceStaysArmed(t *testing.T) {
	m, c, mot := loopByHand(t, 1000)
	c.enabled = true
	mot.setSelfDisabled()

	m.rt.invoke()
	c.sample()
	end := c.disabledSince + motionDisabledDebounce
	if c.disabledSince == 0 || c.wakeAt != end {
		t.Fatalf("first disabled read: since %v, wake %v; want the debounce's end %v", c.disabledSince, c.wakeAt, end)
	}
	// Another change wakes the loop first: its tick consumes the deadline.
	c.wakeAt = 0
	m.rt.invoke()
	c.sample()
	if c.wakeAt != end {
		t.Errorf("after a wake in between the deadline is %v, want it asked for again (%v)", c.wakeAt, end)
	}
}

// TestDeadlinesArmedWhereTheyAreSet: the grip checks after an estop with
// ESTOP_KEEPS_GRIP and after a manual close are set past the point in step
// that arms pending ones; they ask for their wake themselves.
func TestDeadlinesArmedWhereTheyAreSet(t *testing.T) {
	m, c, _ := loopByHand(t, 1000)

	m.cfg.EstopKeepsGrip = true
	m.world.held[0] = heldMaterial{present: true, station: 10}
	c.leaveEstop()
	if c.heldVerify == 0 || c.wakeAt != c.heldVerify {
		t.Errorf("leaving estop: check at %v, wake at %v", c.heldVerify, c.wakeAt)
	}

	// The check found the gripper not actuated and re-armed.
	c.wakeAt = 0
	c.in.pickerOpened[0] = true
	if !c.verifyRestoredHeld() || c.wakeAt != c.heldVerify {
		t.Errorf("re-armed grip check: at %v, wake at %v", c.heldVerify, c.wakeAt)
	}

	m.world.held[0] = heldMaterial{}
	c.wakeAt = 0
	c.rise.pickerClose[0] = true
	c.manualPickers()
	if c.manualGrip[0] == 0 || c.wakeAt != c.manualGrip[0] {
		t.Errorf("manual close: judged at %v, wake at %v", c.manualGrip[0], c.wakeAt)
	}

	// Judged, once the close is on its pin and settled, with the gripper
	// still open: re-armed.
	for armed := c.manualGrip[0]; c.manualGrip[0] == armed; {
		if !c.tick() {
			t.Fatal("the manual close was never judged")
		}
		c.in.pickerOpened[0] = true
		c.wakeAt = 0
		c.updateManualGrip()
		// On its pin and not yet settled: the wake for the settle's end is
		// asked for here, not left to the idle wake.
		if cl := m.rt.in.close[0]; cl.level != 0 && c.manualGrip[0] == armed {
			want := max(time.Duration(cl.since_ns)+settleTime(m.pins.pickSettleTime.Get()), armed)
			if c.wakeAt != want {
				t.Fatalf("manual close on its pin since %v: wake at %v, want %v", cl.since_ns, c.wakeAt, want)
			}
		}
	}
	if c.manualGrip[0] <= c.now || c.wakeAt != c.manualGrip[0] {
		t.Errorf("re-armed manual close: judged at %v, wake at %v", c.manualGrip[0], c.wakeAt)
	}
}

// TestChangeBeforeTheLoopStartsEndsItsFirstWait: the loop starts from the
// change count of the frame it primed on. A change after that frame -- a job
// accepted, even -- has rung already; taking the doorbell's count of the
// moment instead left it to the idle wake.
func TestChangeBeforeTheLoopStartsEndsItsFirstWait(t *testing.T) {
	m, _ := rtModule(t)
	m.rt.invoke()
	m.pins.waitAbort.Set(true)
	m.rt.invoke()

	c := newControl(m)
	c.primeEdges()
	if c.seenChange != uint32(m.rt.in.change) || c.seenChange == 0 {
		t.Fatalf("seenChange = %d after priming, want the frame's %d", c.seenChange, uint32(m.rt.in.change))
	}
	m.pins.startJob.Set(true)
	m.rt.invoke()
	if m.rt.bell.Change() == c.seenChange {
		t.Error("a job accepted after the priming frame would not end the first wait")
	}
}

// TestIdleWorkDetector: an output changed or a motion command sent on a wake
// that only the idle wake caused is counted -- whatever the loop acted on had
// no wake source. A wake for a change or for a deadline a wait asked for is
// none, and neither is what the idle wake is there for: the params.
func TestIdleWorkDetector(t *testing.T) {
	m, c, _ := loopByHand(t, 100000)
	m.timing.idleWake = 5 * time.Millisecond // loopByHand: no loop goroutine reads it concurrently
	tick := func() {
		t.Helper()
		if !c.tick() {
			t.Fatal("the wait did not end")
		}
	}
	want := func(what string, n uint32) {
		t.Helper()
		tick() // the tick after the work judges it
		if got := m.idleWork.Load(); got != n {
			t.Fatalf("%s: idleWork = %d, want %d", what, got, n)
		}
	}
	c.wakeBy(c.now) // as the loop starts: the outputs' first publish
	tick()

	tick() // an idle wake ...
	want("nothing done", 0)

	m.pins.taskTimeout.Set(1.5)
	m.pins.pickers[0].xOffset.Set(3)
	want("only params", 0)

	tick()
	m.rt.requestScene(true)
	want("an output on an idle wake", 1)

	tick()
	_ = m.mc.Abort()
	want("a motion command on an idle wake", 2)

	m.pins.waitAbort.Set(true)
	tick() // a change's wake
	m.rt.requestScene(false)
	want("an output after a change", 2)

	c.wakeBy(c.now + 2*time.Millisecond)
	tick() // a deadline's wake
	m.rt.requestScene(true)
	want("an output at a deadline", 2)

	c.wakeBy(c.now + m.timing.idleWake)
	tick() // a deadline that is the idle wake's time
	m.rt.requestScene(false)
	want("an output at a deadline as far off as the idle wake", 2)

	// A deadline just beyond the idle wake, and the loop a cycle late to
	// read: the idle wake rang, the frame read is the deadline's.
	inner := m.rt.runRT
	m.rt.runRT = func() {
		ch := m.rt.bell.Change()
		if inner(); m.rt.bell.Change() != ch {
			inner()
		}
	}
	due := c.now + m.timing.idleWake + time.Millisecond
	c.wakeBy(due)
	tick()
	if c.now != due {
		t.Fatalf("the frame read is of %v, want the deadline %v", c.now, due)
	}
	m.rt.runRT = inner
	m.rt.requestScene(true)
	want("an output at a deadline that came with the idle wake", 2)
}

// TestLatchTakenInAnActionIsServedAtItsEnd: a tray reset pressed while an
// action ticks the loop -- here the home, which the step runs after it has
// applied the resets -- is latched by a tick inside the action, whose ring it
// takes. The step that follows the action applies it on the frame the action
// ended with; it does not wait for another ring, which may never come
// (runtest pnptask/homing: "tray declared full" on the idle wake, 0.1 s late).
func TestLatchTakenInAnActionIsServedAtItsEnd(t *testing.T) {
	m, c, mot := loopByHand(t, 100000)
	m.pins.machineOn.Set(true)
	c.enabled = true
	mot.st.Enabled = 1
	m.rt.invoke()
	c.sample()
	c.rise.home = true
	tr := &m.pins.trays[0]
	resets := tr.resets.Get()

	inner, runs := m.rt.runRT, 0
	m.rt.runRT = func() {
		runs++
		tr.setFull.Set(runs == 1) // a pulse in the home's first wait
		inner()
	}
	c.stepThrough()
	if runs < 2 {
		t.Fatalf("the home ran %d servo cycles, want the action to tick the loop", runs)
	}
	if !c.allHomed() {
		t.Fatalf("the home did not complete: %v, error-id %d", mot.callList(), m.rt.in.latch.id)
	}
	if got := tr.resets.Get(); got != resets+1 {
		t.Errorf("tray resets = %d after the home, want %d: the set-full pressed during it is still pending", got, resets+1)
	}
}

// TestModelOnThePinsWithItsCommand: what the step recorded in the model goes
// out with the commit a wait starts on, in the servo cycle that carries the
// command it follows from -- not after the wait, a wake later.
func TestModelOnThePinsWithItsCommand(t *testing.T) {
	m, c, _ := loopByHand(t, 1000)
	c.wakeBy(c.now)
	if !c.tick() {
		t.Fatal("the first wait did not end")
	}

	inner, first, runs := m.rt.runRT, false, 0
	m.rt.runRT = func() {
		inner()
		if runs++; runs == 1 {
			first = m.pins.pickers[0].holds.pin.Get()
		}
	}
	m.world.held[0] = heldMaterial{present: true, station: 10}
	c.wakeBy(c.now + 5*time.Millisecond)
	if !c.tick() {
		t.Fatal("the wait did not end")
	}
	if !first {
		t.Error("picker.0.holds was not on its pin in the first cycle of the wait that followed the record")
	}
}

// enableAt notes the servo cycle of the first Enable.
type enableAt struct {
	motionControl
	rt    *rtIO
	cycle atomic.Uint32
}

func (e *enableAt) Enable() error {
	e.cycle.CompareAndSwap(0, e.rt.bell.Cycle())
	return e.motionControl.Enable()
}

// TestFirstStepIsDueAtOnce: the loop's first step -- machine-on's boot edge --
// waits for no change and not for the idle wake. The loop runs the cycle
// function itself here (lockstep) and wakes on its rings only, so the cycle of
// the enable is exact.
func TestFirstStepIsDueAtOnce(t *testing.T) {
	setupPaths(t)
	m := mustLoadModule(t, trajSection+machineIniAxes+pnptaskSection+stationSections, testInstanceName(t))
	mot := newFakeMotion(m.cfg.NumJoints)
	at := &enableAt{motionControl: mot, rt: m.rt}
	m.mc, m.ms = at, mot
	m.pins.machineOn.Set(true)
	ls := driveRT(t, m)
	m.rt.wakeEveryCycle = false // rings only, as on the machine
	if err := m.startControl(); err != nil {
		t.Fatalf("startControl: %v", err)
	}
	t.Cleanup(m.Stop)
	ls.started(m)
	f := &machineFixture{t: t, m: m, mot: mot, ls: ls}

	f.eventually("the boot edge to enable the machine", func() bool { return at.cycle.Load() != 0 })
	if n := at.cycle.Load(); n > 10 {
		t.Errorf("the boot enable came in servo cycle %d, want the loop's first step", n)
	}
}

// TestWaitStandingLooksAgainAfterTheLift: a standing wait runs a deferred
// lift first (D52), and the lift takes wakes of its own. What the wait is for
// can come during the lift, with its ring taken there: the wait looks again
// when the lift is up, it does not sleep for a ring that has been. (Machine
// run 2026-11-13: the scene was granted during the lift after a tray pick,
// and the leg started only on the idle wake, about 0.25 s late, on most
// parts.)
func TestWaitStandingLooksAgainAfterTheLift(t *testing.T) {
	_, c, _ := loopByHand(t, 1000)
	c.in.autoEnable = true

	var liftEnd time.Duration
	lifted := false
	c.lift = pendingLift{on: true, to: c.cmdPos.Z, after: func() { lifted, liftEnd = true, c.now }}
	if err := c.waitStanding(func() bool { return lifted }, "the test", nil); err != nil {
		t.Fatalf("waitStanding: %v", err)
	}
	if !lifted {
		t.Fatal("the deferred lift did not run")
	}
	if c.now != liftEnd {
		t.Errorf("the wait ended %v after the lift was up, want at once: it slept for a ring", c.now-liftEnd)
	}
}
