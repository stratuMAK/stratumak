// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package pnptask

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motctl"
	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motstat"
	"github.com/stratuMAK/stratumak/src/stmak/internal/motsetup"
)

// The control loop's timing. Constants: a test that needs another pace sets
// the instance's loopTiming before the loop starts, never a package variable
// a running loop of another fixture reads.
//
// The loop is driven by the cycle function's frames (PNPTASK_RT_BOUNDARY.md
// §6.1): it sleeps until the doorbell rings -- something it acts on changed,
// or servo time reached the wake time it asked for -- and every time it
// measures is servo time (control.now), not the host's clock.
const (
	// pollInterval is how often the sleeping loop looks at the doorbell: one
	// atomic load, and the bound on how late it sees a ring.
	pollInterval = time.Millisecond

	// idleWake is the default for loopTiming.idleWake: the longest the loop
	// sleeps with nothing to do. Nothing it
	// acts on changes meanwhile, but what it reads that is not in the frame --
	// the params (picker offsets, settle times, task-timeout) -- reaches the
	// frame and the pins at this pace.
	idleWake = 100 * time.Millisecond

	// rtStallTimeout is how long the doorbell's cycle count may stand still
	// before the cycle function counts as not running (§7.1): treated as a
	// motion controller gone.
	rtStallTimeout = time.Second

	// motionEnableTimeout is the default for loopTiming.motionEnable: it bounds
	// the wait for motion to report itself enabled
	// after Enable(). Two servo cycles suffice on a healthy machine, so a hit
	// deadline means the enable was refused or instantly revoked (a tripped
	// limit, say) rather than that the machine is slow.
	motionEnableTimeout = 1 * time.Second

	// motionModeTimeout is the default for loopTiming.motionMode: it bounds a
	// free/teleop/coord mode switch. Motion refuses
	// a switch while it is not in position, so the command is re-sent every
	// cycle until it takes (milltask's guards.go does the same).
	motionModeTimeout = 500 * time.Millisecond

	// commFailure is how long the motion status may stay unreadable before
	// the motion controller counts as gone. A single failure is expected (a
	// frame from before the last motion command); a second of them means the
	// RT side died or detached.
	commFailure = time.Second

	// statusStale is how long the last good status snapshot keeps serving
	// after failed reads, so a single one does not glitch state derived from
	// it -- the homed pin dropping, a jog aborted and re-issued. Conservative,
	// because nothing in the machine state changes uncommanded faster than the
	// estop chain, which has its own pin.
	statusStale = 100 * time.Millisecond

	// homingSettle is how long "no joint homing" must hold before it counts as
	// the end of the homing sequence. motmod's homing FSM has a 1-2 servo-cycle
	// window between HOME_SEQUENCE groups in which no joint reports Homing; a
	// snapshot landing in that window is a group handover, not a finished
	// sequence.
	homingSettle = 50 * time.Millisecond

	// motionDisabledDebounce is how long the status must show motion disabled,
	// while this module believes it enabled, before that counts as a
	// self-disable (following error, amp fault, hard limit, an external enable
	// drop -- all of which latch in motmod). enable() commits c.enabled only on
	// a published Enabled=1, so a single honest sample would already be
	// trustworthy; the debounce is the same defense in depth milltask's monitor
	// keeps (monitor.go checkMotionEnabled).
	motionDisabledDebounce = 30 * time.Millisecond

	// wakeSoon is how soon the loop looks again when it needs the next frame
	// rather than a change: a status refused as older than the last motion
	// command.
	wakeSoon = 2 * time.Millisecond

	// modeResend is how often a mode switch motion has not taken yet is sent
	// again (setMotionMode), the old control cycle's pace.
	modeResend = 10 * time.Millisecond
)

// loopTiming is the part of the loop's timing the tests run at another pace.
// It belongs to one module instance and is fixed before that instance's
// control loop starts (the factory sets the defaults, a test fixture changes
// them before startControl), so the loop goroutine reads it unsynchronized:
// the go statement that starts the loop orders every write before every read.
type loopTiming struct {
	idleWake     time.Duration // idleWake
	motionEnable time.Duration // motionEnableTimeout
	motionMode   time.Duration // motionModeTimeout
	firstFrame   time.Duration // firstFrameTimeout, Start's wait for the first frame
	rtStall      time.Duration // rtStallTimeout
}

func defaultLoopTiming() loopTiming {
	return loopTiming{
		idleWake:     idleWake,
		motionEnable: motionEnableTimeout,
		motionMode:   motionModeTimeout,
		firstFrame:   firstFrameTimeout,
		rtStall:      rtStallTimeout,
	}
}

// motionControl is the motctl subset this module commands. It is an interface,
// not the generated client, so the control loop can be exercised against a
// scripted motion stack — none of the logic below is reachable in a unit test
// otherwise, because a real motmod needs the RT environment.
type motionControl interface {
	// The startup configuration push (§6.1) goes through the same client.
	motsetup.MotionConfig

	Abort() error
	Enable() error
	Disable() error
	SetFree() error
	SetTeleop() error
	SetCoord() error
	JointHome(joint int32) error
	JointUnhome(joint int32) error
	JogCont(num int32, vel float64, isTeleop int32) error
	JogAbort(num int32, isTeleop int32) error

	// Job motion (§7.3) does not go through motctl: a leg's segments and term
	// conds are records in the leg feed, which the cycle function hands motmod
	// one per servo cycle (rtIO.feedLine, PNPTASK_RT_BOUNDARY.md §13).
}

// motionStatus is the motstat subset this module reads.
type motionStatus interface {
	GetStatus() (motstat.MotionStatus, error)
	GetPosFb() (motstat.Pose, error)
	// GetPosCmd is where a job's route planning starts from (§7.3). It is read
	// once per job rather than per cycle: the commanded position runs ahead of
	// the machine while the TP queue drains, and everything a job commands is
	// tracked from this anchor (see seedCmdPos).
	GetPosCmd() (motstat.Pose, error)
}

// The generated clients are what Start actually plugs in; assert the shapes
// here so a GMI regeneration that changes a signature fails to build rather
// than at the type assertion in Start.
var (
	_ motionControl = (*motctl.MotctlClient)(nil)
	_ motionStatus  = (*motstat.MotstatClient)(nil)
)

// inputs is one cycle's reading of every HAL input the control loop reacts to.
// Sampling them all at once keeps a cycle's decisions consistent: an estop that
// arrives mid-cycle is acted on by the next cycle rather than by half of this
// one.
type inputs struct {
	estop      bool
	machineOn  bool
	autoEnable bool
	waitAbort  bool
	sceneHold  bool
	park       bool
	home       bool
	errorReset bool

	// The job handshake. processStep is read every cycle, not only at a job's
	// latch: the tray "empty" outputs are "no slot matching a pick" and the
	// set-full edge writes this value into every slot, both of which are about
	// the step the PLC is asking about right now.
	processStep    uint32
	originID       uint32
	destID         uint32
	deadzoneSelect uint32
	startJob       bool
	stayNear       bool

	pickerOpen  []bool
	pickerClose []bool

	// Per picker, parallel to pins.pickers: the gripper feedback the pick and
	// place sequences read.
	pickerOpened []bool
	pickerClosed []bool

	// Per process station, parallel to pins.procs.
	procBusy     []bool
	procReleased []bool
	// The operator resync edges, the proc-station counterpart of the tray
	// resets below.
	procSetHasMaterial []bool
	procSetEmpty       []bool

	// Per tray station, parallel to pins.trays: the selected geometry, the
	// tray's own process step and the two state-reset requests (D8).
	trayID       []uint32
	trayStep     []uint32
	traySetFull  []bool
	traySetEmpty []bool

	// The z-offset inputs of each tray and process station, added to Z_PICK.
	trayZOffset []float64
	procZOffset []float64

	jogPos   []bool
	jogNeg   []bool
	jogSpeed float64
}

// control is the module's single control goroutine and all of its state.
// Nothing here is touched from another goroutine, so none of it is locked —
// Start creates it, Stop asks it to finish, and everything in between belongs
// to run().
type control struct {
	m *pnptaskModule

	stop chan struct{}
	done chan struct{}
	ctx  context.Context // ends with stop, for the doorbell wait
	quit context.CancelFunc

	// now is the servo time of this cycle's frame: when its inputs were read.
	// Every time the loop measures is a span of it, and a wait's deadline is
	// judged against it: feedback missing from a frame taken before the
	// deadline is no timeout, however late the loop gets to look -- a
	// goroutine descheduled after its sample (a GC pause, a loaded host) must
	// not turn an answer that arrived in time into a fault.
	now time.Duration

	// wakeAt is the earliest deadline asked for since the last wait (wakeBy),
	// 0 for none: the cycle function rings at it, so a wait for time to pass
	// ends without a change. seenChange is the doorbell's change count the
	// loop last woke for; rtStalled says the cycle function stopped running.
	wakeAt     time.Duration
	seenChange uint32
	rtStalled  bool

	// idleOnly: nothing but the idle wake rang for the wake being acted on --
	// no change (seenSig is the frame's sig_changes as last read), no deadline
	// a wait asked for. idleBase and idleCmds are the outputs and the motion
	// command count as that wake found them (noteIdleWork).
	idleOnly bool
	seenSig  uint32
	idleBase outFrame
	idleCmds uint32

	// This cycle's inputs.
	in inputs

	// seen is the cycle function's edge counters as last taken (pnp_rt.h,
	// the edges block): a counter that moved since is an edge.
	seen edgesSeen

	// procPending is a resync request waiting for the current job to end,
	// parallel to world.procs — the proc-station twin of trayPending.
	procPending []*bool

	// trayStep is publish's scratch buffer for the per-tray steps, reused so a
	// function that runs every cycle allocates nothing.
	trayStep []int64

	// rise holds rising edges that have not been acted on yet. They are
	// *latched*, not per-cycle: the long operations of this module — the enable
	// handshake, homing, every action of a job — run inside the loop and tick it
	// themselves (§6.5), so each of them advances the edge detector many times
	// before step() looks again. A per-cycle edge pressed during one of those
	// would be sampled by a nested tick and gone by the time anything could act
	// on it, which is a button press silently doing nothing.
	//
	// Each consumer clears the flag it acts on (see take), and auto mode discards
	// the manual-control edges rather than storing them up (§6.4).
	rise inputs

	// The motion side of this cycle: one status snapshot and the feedback
	// position behind the picker teach pins.
	status     motstat.MotionStatus
	statusOK   bool
	commErrors int           // consecutive failed status reads
	failSince  time.Duration // the servo time of the first of them

	// Machine state as this module sees it.
	estopped bool // estop-on was high and the teardown has run
	enabled  bool // motion is enabled and machine-is-on is set
	enabling bool // enable() is waiting for motion to confirm; see abortCheck

	// disabledSince is when fresh status reads started to show motion
	// disabled while enabled is still true, 0 while they do not — the
	// self-disable watchdog (see motionDisabledDebounce).
	disabledSince time.Duration

	// Jog state per configured axis: which way each axis is currently being
	// jogged (0 = not jogging), so a held pin does not re-issue JogCont every
	// cycle and a released one aborts exactly once.
	jogDir []int

	// parked: the last motion this module commanded was a completed park
	// (D34). Anything that moves the head again, or takes the machine off,
	// clears it.
	parked bool

	// nearAt: the station the head was last lifted to the NEAR_HEIGHT of
	// (D37), 0 for none. Only believed with the head still at that height
	// (travelZ); a jog, a homing or the machine going off forget it, since
	// the head may have been moved by hand meanwhile.
	nearAt uint32

	// lift is a lift out of a station that up() deferred (D52), so the next
	// travel can queue it as one stream with the leg; anything that needs the
	// machine standing runs it first (flushLift).
	lift pendingLift

	// watch is an after hook of a lift that went out with a leg, waiting
	// for motion to pass it (D53); confirms are what afterLift left to be
	// confirmed before the job is done.
	watch    liftWatch
	confirms []func() error

	// queued are the segments the current leg has dispatched, for the
	// distance left in the TP queue (queueDistance, D52).
	queued []queuedSeg

	// lowAt/lowPos: a stay-near place on a LOW_MOVE_MAX tray left the head
	// down at its stroke height there (D38). Only believed while the
	// commanded position is still exactly lowPos.
	lowAt  uint32
	lowPos motctl.Pose

	// cmdPos is the position the module has commanded so far, tracked so a
	// route's segments can be dispatched back to back without waiting for status
	// (see seedCmdPos). motionDispatched says whether anything has been commanded
	// since the last drain; moveID is the serial the moves carry into status.
	cmdPos           motctl.Pose
	motionDispatched bool
	moveID           int32

	// missing is the control loop's side of the pickers' missing flags: set
	// where a pick found nothing, sent with the fault it raises, cleared with
	// the latch. The pins are the cycle function's (the latch).
	missing []bool

	// trayPending is the latched tray reset request per station (D8): the
	// value every slot is to get, snapshotted at press time (set-full carries
	// the process-step the operator saw). nil = nothing pending; a later press
	// overwrites an earlier one. See the latch gating in sample.
	trayPending []*int64

	// heldVerify is when to validate restored held records against the
	// picker feedback, 0 for not pending; see verifyRestoredHeld.
	// heldVerifyWarned keeps the not-actuated warning to one per picker and
	// restart (the validation re-arms until the gripper answers).
	heldVerify       time.Duration
	heldVerifyWarned []bool

	// manualGrip is, per picker, when to validate a manual close against the
	// gripper feedback (§8's manual interplay); 0 = nothing pending.
	// manualGripWarned keeps the not-actuated warning to one per close request
	// (the judgement re-arms until the gripper answers).
	manualGrip       []time.Duration
	manualGripWarned []bool

	// inFlight: a job or park is running (runJobHandshake, runParkRequest);
	// flightResets is the error-reset count as it started. See abortCheck.
	inFlight     bool
	flightResets uint32

	// autoLast is auto-enable as step last saw it, for the release of opened
	// reservations when automatic starts (releaseOpenRetained).
	autoLast bool
}

func newControl(m *pnptaskModule) *control {
	pickers, axes, trays := len(m.pins.pickers), len(m.pins.jog), len(m.pins.trays)
	procs := len(m.pins.procs)
	mk := func() inputs {
		return inputs{
			pickerOpen:         make([]bool, pickers),
			pickerClose:        make([]bool, pickers),
			pickerOpened:       make([]bool, pickers),
			pickerClosed:       make([]bool, pickers),
			trayID:             make([]uint32, trays),
			trayStep:           make([]uint32, trays),
			traySetFull:        make([]bool, trays),
			traySetEmpty:       make([]bool, trays),
			trayZOffset:        make([]float64, trays),
			procZOffset:        make([]float64, procs),
			procBusy:           make([]bool, procs),
			procReleased:       make([]bool, procs),
			procSetHasMaterial: make([]bool, procs),
			procSetEmpty:       make([]bool, procs),
			jogPos:             make([]bool, axes),
			jogNeg:             make([]bool, axes),
		}
	}
	ctx, quit := context.WithCancel(context.Background())
	return &control{
		m:                m,
		stop:             make(chan struct{}),
		done:             make(chan struct{}),
		ctx:              ctx,
		quit:             quit,
		in:               mk(),
		seen:             newEdgesSeen(pickers, trays, procs),
		rise:             mk(),
		jogDir:           make([]int, len(m.pins.jog)),
		trayPending:      make([]*int64, trays),
		procPending:      make([]*bool, procs),
		manualGrip:       make([]time.Duration, pickers),
		manualGripWarned: make([]bool, pickers),
		heldVerifyWarned: make([]bool, pickers),
		missing:          make([]bool, pickers),
	}
}

// edgesSeen is the cycle function's edge counters as the control loop last
// took them, parallel to the edges block of pnp_rt.h.
type edgesSeen struct {
	machineOn, home, errorReset uint32
	// job and park are the handshake numbers taken: the cycle function counts
	// the requests it accepts, and one past what was taken is a request to run.
	job, park                uint32
	pickerOpen, pickerClose  []uint32
	trayReset, trayConflicts []uint32
	procReset, procConflicts []uint32
}

func newEdgesSeen(pickers, trays, procs int) edgesSeen {
	return edgesSeen{
		pickerOpen:    make([]uint32, pickers),
		pickerClose:   make([]uint32, pickers),
		trayReset:     make([]uint32, trays),
		trayConflicts: make([]uint32, trays),
		procReset:     make([]uint32, procs),
		procConflicts: make([]uint32, procs),
	}
}

// moved reports whether a counter moved since it was last seen, and takes it.
func moved(cur uint32, seen *uint32) bool {
	m := cur != *seen
	*seen = cur
	return m
}

// take consumes a latched edge: it reports whether the edge was pending and
// clears it, so one press produces exactly one action.
func take(edge *bool) bool {
	if !*edge {
		return false
	}
	*edge = false
	return true
}

func (c *control) start() {
	// Prime the edge detector before the loop goroutine exists: any pin
	// written after start returns is then a real change, while levels already
	// present now are stale boot state (see primeEdges).
	c.primeEdges()
	c.now = time.Duration(c.m.rt.in.servo_ns)
	// The first step is due at once: machine-on's boot edge and what the
	// model publishes wait for no change.
	c.wakeBy(c.now)
	// Restored held records re-drove their close outputs (world.restore);
	// schedule the one-shot grip validation for after the pick settle time
	// has given the gripper feedback a chance to arrive. Only records that
	// came from storage are flagged — a record seeded any other way made no
	// claim about the close output and is not ours to judge.
	for n := range c.m.world.restoredHeld {
		if c.m.world.restoredHeld[n] {
			c.heldVerify = c.now + settleTime(c.m.pins.pickSettleTime.Get())
			break
		}
	}
	go c.run()
}

// verifyRestoredHeld is the check behind a restored held record: the record
// claims a part, the re-driven close output claims a grip — the gripper
// feedback now says whether the part is actually there. Fully closed says it
// may not be: the jaws met each other, or the sensor reads high on a gripped
// pin (D43). The record becomes material of unknown origin, with a warning
// naming the station the part came from, and nothing is opened (D56): the
// operator's manual open resolves it.
//
// Still opened is NOT that (pre-merge review 2026-09-08): it means the gripper
// has not actuated yet — the close output was re-driven a few cycles ago, and
// a pneumatic gripper is nowhere near shut after PICK_SETTLE_TIME's default of
// 0 (one frame after the close reached its pin). Reading it as "part gone"
// dropped the close output on a part the record correctly described, mid
// re-grip, and lost the §8 swap obligation with it. The verdict is re-armed
// instead, warned once, exactly as updateManualGrip treats the same reading:
// the close output stays high and the record stands until the gripper
// answers.
//
// It reports whether any record is still waiting on that answer.
func (c *control) verifyRestoredHeld() (pending bool) {
	for n := range c.m.world.restoredHeld {
		if !c.m.world.restoredHeld[n] {
			continue
		}
		if !c.m.world.held[n].present {
			c.m.world.restoredHeld[n] = false
			continue // estop or a manual open already resolved it
		}
		switch {
		case c.in.pickerClosed[n]:
			// Nothing is opened here: the check runs when an estop clears or
			// after a restart, with no command standing, and the closed
			// sensor has read high on a gripped pin (D43) -- opening on its
			// word dropped the part where the head stood. The close output
			// stays as it is and the record becomes material of unknown
			// origin: the picker counts occupied, no job starts from it, and
			// the operator's manual open is what lets go of whatever is, or
			// is not, in the jaws.
			c.m.world.restoredHeld[n] = false
			station := c.m.world.held[n].station
			c.m.world.unknownHeld(n)
			c.m.logger.Warn("pnptask: the picker reads closed over its held material, the part may be gone — open the picker by hand",
				"picker", n, "station", station)
		case c.in.pickerOpened[n]:
			if !c.heldVerifyWarned[n] {
				c.heldVerifyWarned[n] = true
				c.m.logger.Warn("pnptask: the re-driven close has not actuated the picker, the restored held record is unverified until it does",
					"picker", n, "station", c.m.world.held[n].station)
			}
			pending = true
		default:
			c.m.world.restoredHeld[n] = false
		}
	}
	if pending {
		c.heldVerify = c.now + settleTime(c.m.pins.pickSettleTime.Get())
		c.wakeBy(c.heldVerify)
	}
	return pending
}

// heldVerifyReady reports whether the pending restored-held check may read
// the feedback in this frame: past heldVerify, and past the pick settle time
// from each checked picker's close output reaching its pin (gripDue) -- a
// restored record re-drove that output just before the loop started, and the
// gripper's answer to it is what the check reads. It asks for the wake it is
// still short of.
func (c *control) heldVerifyReady() bool {
	ready := true
	for n := range c.m.world.restoredHeld {
		if c.m.world.restoredHeld[n] && c.m.world.held[n].present && !c.gripJudgeable(n, c.heldVerify) {
			ready = false
		}
	}
	if ready && c.now < c.heldVerify {
		c.wakeBy(c.heldVerify)
		ready = false
	}
	return ready
}

// settleRestoredHeld runs any pending restored-held validation to completion
// before the caller may trust the held records. The countdown normally ticks in
// step(), but a job blocks step() for its whole duration — a start-job arriving
// inside the settle window would otherwise validate against records nothing has
// verified yet (runJob is the caller). The wait is bounded by the settle time
// from the close outputs' arrival on their pins (heldVerifyReady) and still
// runs the abort check at every wake.
//
// A validation that re-arms — the gripper has not actuated — ends the job
// with PICKER_CLOSE_FAILED rather than waiting on: the auto path faults the
// same reading with that id, and a job silently parked on a gripper with its
// air off is a job the PLC cannot tell from a hung one. The validation itself
// keeps re-arming in step(), so the job can be re-commanded once the gripper
// has answered.
func (c *control) settleRestoredHeld() error {
	for c.heldVerify > 0 {
		if !c.heldVerifyReady() {
			if !c.tick() {
				return errStopping
			}
			if err := c.abortCheck(); err != nil {
				return err
			}
			continue
		}
		c.heldVerify = 0
		if c.verifyRestoredHeld() {
			for n := range c.m.world.restoredHeld {
				if c.m.world.restoredHeld[n] {
					return faultf(errPickerCloseFail,
						"picker %d: opened is still high after the pick settle time, so the held record restored from storage (material from station %d) cannot be verified — the job is refused until the gripper actuates",
						n, c.m.world.held[n].station)
				}
			}
		}
	}
	return nil
}

// shutdown asks the loop to finish and waits for it. Safe to call on a control
// that was never started only via the module's nil check — see Stop.
func (c *control) shutdown() {
	close(c.stop)
	c.quit()
	<-c.done
}

func (c *control) run() {
	defer close(c.done)

	c.m.logger.Debug("pnptask control loop running", "idle_wake", c.m.timing.idleWake)
	for c.tick() {
		c.stepThrough()
	}
	c.park()
}

// stepThrough runs step until one runs without ticking. An action -- a homing,
// a job -- ticks this loop itself, and what its ticks sample is latched for a
// step to take: a tray or station reset, a press. That step is owed on the
// frame the action ended with, not on the next ring: the ring that brought
// the latch was taken inside the action, and nothing may ring again for an
// idle wake (a tray declared full during a home's last wait was applied 0.1 s
// late, on the idle wake). step on a frame it has already acted on does
// nothing new, as on any idle wake.
func (c *control) stepThrough() {
	for {
		w := c.m.wakes.Load()
		c.step()
		if c.m.wakes.Load() == w {
			return
		}
		select {
		case <-c.stop:
			return
		default:
		}
	}
}

// wakeBy asks for the next wait to end by servo time t at the latest (0: no
// deadline): what a wait for time to pass sets before it ticks.
func (c *control) wakeBy(t time.Duration) {
	if t > 0 && (c.wakeAt == 0 || t < c.wakeAt) {
		c.wakeAt = t
	}
}

// settleTime is a settle time in servo time. A settle ends on the first frame
// at or past its anchor plus this, and that frame has to be a later one than
// the anchor's: a settle time of 0 is one servo time unit, so the judgement
// still reads a frame sampled after the anchor.
func settleTime(seconds float64) time.Duration {
	if d := time.Duration(seconds * float64(time.Second)); d > 0 {
		return d
	}
	return time.Nanosecond
}

// gripDue is when picker pk's feedback answers the close output it is
// commanded to now: settle after the cycle function's run that put that level
// on the pin (pnp_rt_close_t). Not after the frame the loop wrote it from --
// the command reaches the pin in the first run after its commit, a cycle
// later at best and several on a loaded host, and every cycle of that came
// off the settle time. ok is false while the commanded level is not on the
// pin yet; the frame that shows it there rings (pnp_rt_sig_t.closes).
//
// A level that has stood on the pin for longer is due from when it came; the
// callers add a not-before of their own (the call, the arming), since a
// standing level says nothing about where the jaws are after the air came
// back.
func (c *control) gripDue(pk int, settle time.Duration) (due time.Duration, ok bool) {
	cl := &c.m.rt.in.close[pk]
	if (cl.level != 0) != c.m.pins.pickers[pk].close.Get() {
		return 0, false
	}
	// The run that wrote the level read its inputs before: even a settle of
	// 0 is judged on a later frame.
	return time.Duration(cl.since_ns) + max(settle, time.Nanosecond), true
}

// gripJudgeable reports whether a grip check armed for notBefore may read
// picker pk's feedback in this frame: past notBefore, and past the pick settle
// time from the close output's arrival on the pin (gripDue). It asks for the
// wake it is still short of.
func (c *control) gripJudgeable(pk int, notBefore time.Duration) bool {
	due, ok := c.gripDue(pk, settleTime(c.m.pins.pickSettleTime.Get()))
	if !ok {
		return false
	}
	due = max(due, notBefore)
	if c.now < due {
		c.wakeBy(due)
		return false
	}
	return true
}

// tick is one wake of the loop (PNPTASK_RT_BOUNDARY.md §6.1): commit what the
// step wrote, sleep until the cycle function rings -- something the loop acts
// on changed, or the wake time came -- then read the frame and do the work
// every state owes: the outputs that mirror state, persistence. It reports
// false when the module is shutting down, which is why every wait in this file
// goes through it. A wait for time to pass sets its deadline first (wakeBy);
// with none the loop sleeps until a change, or idleWake.
func (c *control) tick() bool {
	// What the step wrote since the last tick goes out together, before the
	// wait: a picker closed and a dwell started reach the pins in the same
	// servo cycle, never one without the other. The model with them: what an
	// action recorded -- a part placed, a slot emptied -- is on the pins with
	// the command it follows from, not a wake later.
	c.publish()
	c.noteIdleWork()
	wake, due := c.now+c.m.timing.idleWake, c.wakeAt
	if due != 0 && due < wake {
		wake = due
	}
	// A deadline already due rings in the next cycle. Sent as it is it could
	// be the very time the function rang for last -- it rings once per
	// wake_at -- and nothing would end the wait.
	if wake <= c.now {
		wake = c.now + time.Nanosecond
	}
	c.wakeAt = 0
	c.m.rt.setWake(wake)
	c.m.rt.commit()
	if !c.wait() {
		return false
	}
	c.m.wakes.Add(1)
	c.sample()
	// Was it the idle wake alone: servo time at the idle wake, no change in
	// the frame, and short of any deadline a wait asked for (one beyond the
	// idle wake can have come by the frame read). The unit tests' loop wakes
	// every cycle with no ring at all.
	sig := uint32(c.m.rt.in.sig_changes)
	c.idleOnly = c.now >= wake && sig == c.seenSig && (due == 0 || c.now < due) && !c.m.rt.wakeEveryCycle
	c.seenSig = sig
	if c.idleOnly {
		c.idleBase, c.idleCmds = c.m.rt.sent, c.m.rt.cmds
	}
	c.checkLiftWatch()
	c.publish()
	// Persisting from here rather than from step() is what keeps the state of
	// a long action durable: the actions of a job tick through this function,
	// so a slot emptied halfway through a pick is written at once instead of
	// at the end of the job.
	c.m.world.flush()
	c.m.rt.commit()
	return true
}

// noteIdleWork is the detector for a missing wake source. The idle wake turns
// one into a delay of up to idleWake that nothing shows; so when the loop has
// changed an output or sent a motion command on a wake that only the idle wake
// caused, it acted on something no ring announced, and says so.
func (c *control) noteIdleWork() {
	if !c.idleOnly {
		return
	}
	c.idleOnly = false
	cmd := c.m.rt.cmds != c.idleCmds
	if !cmd && !c.m.rt.actedSince(&c.idleBase) {
		return
	}
	c.m.logger.Warn("pnptask: the loop acted on an idle wake: something it acts on has no wake source",
		"count", c.m.idleWork.Add(1), "motion_command", cmd, "servo_time", c.now)
}

// wait sleeps until the doorbell rings past seenChange. In the unit tests
// (rtIO.runRT) the loop is the servo thread: it runs the cycle function itself
// until it rings, each run when the test grants it. It reports false on
// shutdown.
func (c *control) wait() bool {
	bell := c.m.rt.bell
	if run := c.m.rt.runRT; run != nil {
		for {
			select {
			case <-c.stop:
				return false
			default:
			}
			run()
			if ch := bell.Change(); ch != c.seenChange || c.m.rt.wakeEveryCycle {
				c.seenChange = ch
				return true
			}
		}
	}
	if h := c.m.rt.beforeWait; h != nil {
		h()
	}
	ch, err := bell.Wait(c.ctx, c.seenChange, pollInterval, c.m.timing.rtStall)
	switch {
	case c.ctx.Err() != nil:
		return false
	case err != nil:
		// The cycle function stopped running (§7.1): nothing will ring. The
		// loop goes on with the frame it has, and step treats the machine as
		// motion lost until the cycles come back.
		if !c.rtStalled {
			c.m.logger.Error("pnptask: the cycle function stopped running", "error", err)
		}
		c.rtStalled = true
	default:
		c.rtStalled = false
		c.seenChange = ch
	}
	return true
}

// sample reads the HAL inputs and the motion status for this cycle and derives
// the rising edges against the previous one.
func (c *control) sample() {
	p := c.m.pins

	// One frame of the cycle function: every input from the same moment of
	// the servo thread. The order the fields are read in does not matter any
	// more -- start-job and the parameters it carries, deadzone-select and the
	// trigger that follows a scene change all come from one sample.
	c.m.rt.read()
	f := &c.m.rt.in
	c.now = time.Duration(f.servo_ns)
	c.in.estop = b8(f.estop_on)
	c.in.machineOn = b8(f.machine_on)
	c.in.autoEnable = b8(f.auto_enable)
	c.in.waitAbort = b8(f.wait_abort)
	c.in.sceneHold = b8(f.scene_hold)
	c.in.park = b8(f.park)
	c.in.home = b8(f.home)
	c.in.errorReset = b8(f.error_reset)
	c.in.startJob = b8(f.start_job)
	c.in.stayNear = b8(f.stay_near)
	c.in.processStep = uint32(f.process_step)
	c.in.originID = uint32(f.origin_id)
	c.in.destID = uint32(f.dest_id)
	c.in.deadzoneSelect = uint32(f.deadzone_select)
	for i := range p.pickers {
		fp := &f.picker[i]
		c.in.pickerOpen[i] = b8(fp.manual_open)
		c.in.pickerClose[i] = b8(fp.manual_close)
		c.in.pickerOpened[i] = b8(fp.opened)
		c.in.pickerClosed[i] = b8(fp.closed)
	}
	for i := range p.trays {
		ft := &f.tray[i]
		c.in.trayID[i] = uint32(ft.tray_id)
		c.in.trayStep[i] = uint32(ft.step)
		c.in.traySetFull[i] = b8(ft.set_full)
		c.in.traySetEmpty[i] = b8(ft.set_empty)
		c.in.trayZOffset[i] = float64(ft.z_offset)
	}
	for i := range p.procs {
		fs := &f.proc[i]
		c.in.procBusy[i] = b8(fs.busy)
		c.in.procReleased[i] = b8(fs.released)
		c.in.procSetHasMaterial[i] = b8(fs.set_has_material)
		c.in.procSetEmpty[i] = b8(fs.set_empty)
		c.in.procZOffset[i] = float64(fs.z_offset)
	}
	for i := range p.jog {
		c.in.jogPos[i] = b8(f.jog[i].pos)
		c.in.jogNeg[i] = b8(f.jog[i].neg)
	}
	c.in.jogSpeed = float64(f.jog_speed)

	// The edges were counted by the cycle function, every servo cycle, and
	// gated there on what the inputs say at the press: machine-on, home and
	// park not under estop (a machine-on edge during estop must not enable the
	// machine at estop clear, the post-estop cycle rule of §6.2; a home press
	// during estop must not home on reset), the manual picker presses neither
	// under estop nor in auto (§6.4). A pulse of one servo cycle counts, and
	// none is lost between two wakes of the loop.
	//
	// What the latches are FOR -- a valid press surviving a long job's nested
	// ticks -- is unchanged: the edges are OR-ed into them. The gates on the
	// handshake state are the cycle function's too, applied at the press: a
	// home press while a job or park runs is not counted -- deferred, it
	// arrived as a surprise homing sequence the moment the job completed
	// (§12.3, resolved) -- and an error-reset is counted only when it cleared
	// the latch, so it is the news that the latch is clear, not a request.
	// start-job and park are not edges here: the function accepts them itself
	// (step).
	e := &f.edges
	if moved(uint32(e.machine_on), &c.seen.machineOn) {
		c.rise.machineOn = true
	}
	if moved(uint32(e.home), &c.seen.home) {
		c.rise.home = true
	}
	if moved(uint32(e.error_reset), &c.seen.errorReset) {
		c.rise.errorReset = true
	}
	for i := range p.pickers {
		if moved(uint32(e.picker[i].open), &c.seen.pickerOpen[i]) {
			c.rise.pickerOpen[i] = true
		}
		if moved(uint32(e.picker[i].close), &c.seen.pickerClose[i]) {
			c.rise.pickerClose[i] = true
		}
	}
	// The tray resets latch a pending VALUE, not a boolean: set-full means "all
	// slots become this tray's process step", taken at the press (the cycle
	// function carries the step of that servo cycle) so a step pin that moves
	// before the reset is consumed cannot mark the tray wrongly. Later presses
	// overwrite earlier ones (last wins); two edges in the SAME servo cycle are
	// a contradictory pair, which the cycle function counts as a conflict and
	// nothing else.
	for i := range p.trays {
		r := &e.tray[i]
		if moved(uint32(r.conflicts), &c.seen.trayConflicts[i]) {
			c.m.logger.Debug("pnptask: tray set-full and set-empty in the same cycle, ignored",
				"station", c.m.world.trays[i].cfg.ID)
		}
		if moved(uint32(r.count), &c.seen.trayReset[i]) {
			v := int64(r.value)
			c.trayPending[i] = &v
		}
	}
	// The proc-station resync (§6.4), latched exactly like the tray resets and
	// consumed in updateStations. Applying it here would change the model under
	// a running job — sample() ticks throughout an action, updateStations does
	// not — and a fixture that went from occupied to empty mid-place is a lie
	// the job would then act on.
	for i := range p.procs {
		r := &e.proc[i]
		if moved(uint32(r.conflicts), &c.seen.procConflicts[i]) {
			c.m.logger.Debug("pnptask: proc set-has-material and set-empty in the same cycle, ignored",
				"station", c.m.world.procs[i].cfg.ID)
		}
		if moved(uint32(r.count), &c.seen.procReset[i]) {
			v := r.value != 0
			c.procPending[i] = &v
		}
	}

	if st, err := c.m.ms.GetStatus(); err != nil {
		if c.commErrors == 0 {
			c.failSince = c.now
		}
		c.commErrors++
		// A frame from before the last motion command: the next one will do,
		// and nothing has to change for it to come.
		c.wakeBy(c.now + wakeSoon)
	} else {
		c.commErrors = 0
		c.status = st
		// The self-disable watchdog judges only fresh reads: a failed read
		// re-serves the last snapshot and proves nothing either way. It runs
		// only while this module believes the machine is on — its own disable
		// paths reset it by clearing enabled.
		switch {
		case !c.enabled || st.Enabled != 0:
			c.disabledSince = 0
		case c.disabledSince == 0:
			c.disabledSince = c.now
		}
	}
	// The debounce's end is asked for at every wake until it comes: a wake
	// for something else in between takes the deadline with it.
	if c.enabled && c.disabledSince != 0 && c.now < c.disabledSince+motionDisabledDebounce {
		c.wakeBy(c.disabledSince + motionDisabledDebounce)
	}
	// A failed read keeps serving the last good snapshot for a bounded time
	// (statusStale) instead of invalidating it outright: a single one must not
	// glitch the homed pin low or abort a running jog. Beyond it the snapshot
	// is stale and everything derived from it turns conservative; commFailure
	// then declares motion gone.
	c.statusOK = c.statusAge() <= statusStale
}

// statusAge is how long, in servo time, the status reads have been failing:
// since the first of the current run of failures, 0 with the last read good.
// Measured from the first FAILED read, not from the last good one: the loop
// can be busy for a while between two reads -- a route plan; before the leg
// feed, a smoothed leg's dispatch held it for a servo cycle per segment, ~0.8 s
// at the most -- and the first read after a motctl command is routinely
// refused (a frame from the cycle of that command). Counted from the last good
// read, that read made the snapshot stale at once and dropped homed for a wake
// (machine test 2026-11-09: the camera station faulted "portal not homed" and
// automatic went off).
func (c *control) statusAge() time.Duration {
	if c.commErrors == 0 {
		return 0
	}
	return c.now - c.failSince
}

// commLost reports whether the motion controller counts as gone: no good
// status for commFailure, or the cycle function not running at all.
func (c *control) commLost() bool { return c.rtStalled || c.statusAge() >= commFailure }

// primeEdges takes the cycle function's edge counters as they stand, so an
// edge counted before the loop existed does not fire on its first cycle, and
// the cycle function's own first run only primed: a one-shot input already
// high then is no edge either. home, error-reset, the manual picker pins and
// the tray set-full/set-empty pins are requests for an action; a PLC that
// latches them across a stmakd restart is not re-issuing them, and acting on
// the stale level would home the machine, close a picker or wipe a tray's slot
// state at boot with nobody asking (D25/D26/§5.2 specify rising-edge
// semantics). machine-on is the exception -- it is the standing request for the
// machine, and its boot edge is wanted -- so it is raised here from the level.
//
// tray-id needs no priming: it is a level, and updateStations compares it against
// the geometry the model has actually selected — which world.start has already
// taken from this same pin, so the boot value is by construction not a change.
func (c *control) primeEdges() {
	c.m.rt.read()
	f := &c.m.rt.in
	c.seen.takeAll(&f.edges)
	// machine-on is the standing request for the machine: held high at start
	// (and not under estop) it counts as the boot edge (D26).
	c.rise.machineOn = b8(f.machine_on) && !b8(f.estop_on)
	// The handshakes: everything the function accepted is taken, but for one
	// it accepted and nobody has ended -- an edge between the function's first
	// run and now. That one is still to run, or busy would never fall. A
	// start-job already high at the function's first run is no edge at all
	// (D26): it only primed.
	c.seen.job = uint32(f.job.seq)
	c.seen.park = uint32(f.park_seq)
	// The rings up to this frame are taken with it. Not the doorbell's count
	// of now: a change since the frame -- a job accepted, even -- has rung
	// already, and must end the loop's first wait.
	c.seenChange = uint32(f.change)
	c.seenSig = uint32(f.sig_changes)
	if b8(f.busy) {
		if b8(f.busy_park) {
			c.seen.park--
		} else {
			c.seen.job--
		}
	}
}

// jobRequest reports a job the cycle function has accepted and the loop has
// not taken yet, and takes it. Jobs are one at a time (D12): the function
// accepts none while one is busy, so there is never more than one.
func (c *control) jobRequest() (uint32, bool) {
	seq := uint32(c.m.rt.in.job.seq)
	if seq == c.seen.job {
		return 0, false
	}
	c.seen.job = seq
	return seq, true
}

// parkRequest is jobRequest for park.
func (c *control) parkRequest() (uint32, bool) {
	seq := uint32(c.m.rt.in.park_seq)
	if seq == c.seen.park {
		return 0, false
	}
	c.seen.park = seq
	return seq, true
}

// refuse ends a request without running it: the fault (if any) is raised and
// goes out with the end, so busy falls with the reason next to it.
func (c *control) refuse(seq uint32, park bool, err error) {
	c.raise(err)
	if park {
		c.m.rt.endPark(seq)
	} else {
		c.m.rt.endJob(seq)
	}
	c.m.rt.commit()
	c.m.handshakes.Add(1)
}

// step is one cycle's decisions. Order matters: the machine state is settled
// before anything is published, and manual controls only ever run once the
// machine half of the cycle is done.
func (c *control) step() {
	if c.commLost() {
		c.motionLost()
		// A request accepted meanwhile ends at once, with the fault motionLost
		// latched: busy must not stand until comm comes back.
		if seq, ok := c.jobRequest(); ok {
			c.refuse(seq, false, nil)
		}
		if seq, ok := c.parkRequest(); ok {
			c.refuse(seq, true, nil)
		}
		return
	}
	if c.heldVerify > 0 && c.heldVerifyReady() {
		c.heldVerify = 0
		c.verifyRestoredHeld()
	}
	// Runs in both modes: a mode switch between the manual close and the moment
	// its feedback settles must not leave the record undecided, and the engine
	// reads that record on the very next job.
	c.updateManualGrip()
	if err := c.updateMachine(); err != nil {
		c.raise(err)
	}
	if take(&c.rise.errorReset) {
		c.clearError()
	}

	// The tray state resets are the operator's way to resync the model with the
	// physical world (§6.4), so they are honored in both modes — a tray refilled
	// by hand is exactly the situation manual mode exists for. What they
	// changed is published at once, so a reset's count (tray.N.resets) and the
	// model it produced go out in the same commit.
	c.updateStations()
	c.publish()

	// The homing request is honored in both modes (D25): in auto mode a PLC
	// that wants the machine homed before its first job should not have to
	// drop auto-enable to ask for it, and in manual mode it is the only way to
	// get an AUTOHOME = 0 machine homed enough to jog.
	if take(&c.rise.home) {
		if err := c.runHoming(); err != nil && !errors.Is(err, errStopping) {
			c.raise(err)
		}
	}

	if c.in.autoEnable && !c.autoLast {
		c.releaseOpenRetained()
	}
	c.autoLast = c.in.autoEnable

	if c.in.autoEnable {
		// Auto mode: the manual controls are inert, and a jog left running by
		// the mode switch must not stay running (§6.4). Presses made IN auto
		// mode were never latched (the gate in sample); the discard here kills
		// the other direction — a press made in manual mode whose latch was
		// still pending when the PLC switched to auto. Either way, a press
		// outside manual mode's reach is ignored, not queued.
		c.stopJogs()
		for i := range c.rise.pickerOpen {
			c.rise.pickerOpen[i], c.rise.pickerClose[i] = false, false
		}
		if seq, ok := c.parkRequest(); ok {
			c.runParkRequest(seq)
		}
		if seq, ok := c.jobRequest(); ok {
			// The job runs to completion inside this call, ticking this same
			// loop: that is what makes an estop end it wherever it is (§6.5).
			c.runJobHandshake(seq)
		}
		return
	}
	c.manualPickers()
	c.jog()
	// §6.4: in manual mode a request is refused, latched like any other error,
	// and the handshake ends with it, so busy falls with the reason.
	if seq, ok := c.parkRequest(); ok {
		c.refuse(seq, true, faultf(errAutoDisabled, "park while auto-enable is low"))
	}
	if seq, ok := c.jobRequest(); ok {
		c.refuse(seq, false, faultf(errAutoDisabled, "start-job while auto-enable is low"))
	}
}

// updateMachine is the estop/enable sequencing of §6.2.
func (c *control) updateMachine() error {
	if c.in.estop {
		c.enterEstop()
		return nil
	}
	if c.estopped {
		// Leaving estop does NOT re-enable the machine: machine-on has to be
		// cycled. A level that is still high from before the estop is not a
		// request to start moving again — the operator has to ask.
		c.estopped = false
		c.leaveEstop()
		c.m.logger.Info("pnptask: estop cleared, machine-on must be cycled to enable")
	}

	if err := c.checkMotionEnabled(); err != nil {
		return err
	}

	switch requested := take(&c.rise.machineOn); {
	case requested && !c.enabled:
		err := c.enable()
		var f *pnpFault
		if errors.As(err, &f) && f.id == errMachineOff {
			// machine-on was withdrawn while the enable was in flight: the
			// request is gone, so this is a cancellation, not a fault — the
			// machine simply stays off (see abortCheck's enabling clause).
			c.m.logger.Info("pnptask: machine-on withdrawn during enable, staying off")
			return nil
		}
		return err
	case !c.in.machineOn && c.enabled:
		c.disable("machine-on dropped")
	}
	return nil
}

// enterEstop is the estop teardown. It is idempotent: both the per-cycle check
// and every wait's abort check call it, and only the first one does the work.
func (c *control) enterEstop() {
	if c.estopped {
		return
	}
	c.estopped = true
	c.enabled = false
	// Latches from before the estop die with it: a machine-on, home or manual
	// picker press that was valid when made must not fire into the post-estop
	// world — leaving estop requires fresh requests (§6.2). The latch gating in
	// sample() stops NEW presses during the estop; this stops the ones already
	// pending when it hit. error-reset deliberately survives: clearing a fault
	// is valid in estop, and its gate (a fault was latched) still held.
	c.rise.machineOn = false
	c.rise.home = false
	c.parked = false
	c.nearAt = 0
	c.lowAt = 0
	c.dropLift()
	for i := range c.rise.pickerOpen {
		c.rise.pickerOpen[i], c.rise.pickerClose[i] = false, false
	}
	c.clearJogState()
	_ = c.m.mc.Abort()
	_ = c.m.mc.Disable()
	c.m.pins.machineIsOn.Set(false)
	// The fixture release requests go low with it: a request an aborted action
	// left standing would hold a station's clamp open indefinitely (D19).
	for i := range c.m.pins.procs {
		c.m.pins.procs[i].release.Set(false)
	}
	if c.m.cfg.EstopKeepsGrip {
		// D39: the close outputs and the held records stand; the grip is
		// checked against the feedback when the estop clears (leaveEstop).
		c.m.logger.Warn("pnptask: estop — motion aborted and disabled, pickers kept")
		return
	}
	// D14: estop is the one event that drops held material. Everywhere else
	// the close outputs keep their state so a part stays gripped.
	for i := range c.m.pins.pickers {
		c.m.pins.pickers[i].close.Set(false)
	}
	// The close outputs just went low, so whatever was gripped is on the table:
	// the held-material records (D20) describe a world that no longer exists and
	// would otherwise send the next job to place a part nobody is holding. The
	// retained ids of §8.1 go with them; any grip judgement still counting
	// down dies with its record — updateManualGrip cancels itself when the
	// record it judges is gone, so no clearing site owes it a manual zero.
	c.m.world.clearAllHeld()
	c.m.logger.Warn("pnptask: estop — motion aborted and disabled, pickers released")
}

// leaveEstop schedules the grip check of D39: with ESTOP_KEEPS_GRIP the held
// records outlived the estop, but the air behind the grippers may not have —
// a part can have slipped out meanwhile. The check is the one a restored
// record gets after a restart (verifyRestoredHeld): closed makes it material
// of unknown origin with a warning, still opened waits for the gripper, anything
// else confirms it. After the pick settle time, so the feedback has settled
// on the returning air.
func (c *control) leaveEstop() {
	if !c.m.cfg.EstopKeepsGrip {
		return
	}
	pending := false
	for n := range c.m.world.held {
		if c.m.world.held[n].present {
			c.m.world.restoredHeld[n] = true
			pending = true
		}
	}
	if pending {
		c.heldVerify = c.now + settleTime(c.m.pins.pickSettleTime.Get())
		c.wakeBy(c.heldVerify)
	}
}

// enable brings the machine up: Enable(), then wait for a published status that
// actually reports it. Committing machine-is-on before that would hand the PLC
// a machine that is not yet enabled, and hide an enable motion refused outright.
func (c *control) enable() error {
	if err := c.m.mc.Enable(); err != nil {
		return faultf(errMotionError, "enabling motion: %v", err)
	}
	// enabling arms abortCheck's machine-on clause for the wait below: without
	// it, a machine-on withdrawn during this wait could not cancel the enable
	// (c.enabled is still false), and machine-is-on would pulse true against
	// the withdrawn request.
	c.enabling = true
	defer func() { c.enabling = false }()
	if err := c.waitUntil(errMotionError, c.m.timing.motionEnable, "motion to report enabled",
		func() bool { return c.statusOK && c.status.Enabled != 0 }); err != nil {
		// Stay off and report rather than flapping on and off.
		_ = c.m.mc.Disable()
		c.m.pins.machineIsOn.Set(false)
		return err
	}
	c.enabled = true
	c.m.pins.machineIsOn.Set(true)
	c.m.logger.Info("pnptask: machine on")
	return nil
}

// disable stops the machine on request (machine-on dropped) or on shutdown.
// Motion is aborted before the enable is dropped so the machine decelerates
// under control instead of being cut loose mid-move. The picker outputs are
// deliberately untouched (D14).
func (c *control) disable(reason string) {
	c.parked = false
	c.nearAt = 0
	c.lowAt = 0
	c.dropLift()
	c.stopJogs()
	_ = c.m.mc.Abort()
	_ = c.m.mc.Disable()
	c.enabled = false
	c.m.pins.machineIsOn.Set(false)
	c.m.logger.Info("pnptask: machine off", "reason", reason)
}

// checkMotionEnabled is the self-disable watchdog: motion reporting itself
// disabled while this module still believes the machine is on means motion
// tripped on its own — a following error, an amp fault, a hard limit, an
// external enable drop, all of which latch in motmod (milltask's monitor
// watches for the same thing, monitor.go checkMotionEnabled). The machine is
// taken off the books immediately: machine-is-on is the pin the PLC interlocks
// on, and leaving it high would advertise a machine that no longer exists —
// while a running job would sit in a timeout-free motion wait until something
// unrelated ended it. It runs from updateMachine for an idle machine and from
// abortCheck for one inside a wait. machine-on has to be cycled afterwards,
// exactly like after an estop: the level still high from before the trip is
// not a request to start moving again.
func (c *control) checkMotionEnabled() error {
	if !c.enabled || c.disabledSince == 0 || c.now-c.disabledSince < motionDisabledDebounce {
		return nil
	}
	c.disable("motion disabled itself")
	return faultf(errMotionError,
		"motion disabled itself (following error, amp fault, hard limit or an external enable drop) — cycle machine-on once the cause is fixed")
}

// motionLost handles a motion controller that stopped answering. There is
// nothing left to command — Disable would go to the same dead interface — so
// this only publishes the fault and drops machine-is-on, which is what the PLC
// interlocks on.
func (c *control) motionLost() {
	if c.enabled {
		c.enabled = false
		c.clearJogState()
		c.m.pins.machineIsOn.Set(false)
	}
	// Presses made during the outage die with it, every cycle it lasts:
	// step() returns right after this call, so no consumer runs while comm is
	// down, but sample() keeps latching edges — and an operator's manual-close
	// on a machine that appears dead must not fire the gripper shut minutes
	// later when comm happens to recover (same rule as enterEstop's latch
	// clearing; error-reset survives for the same reason it survives there).
	c.rise.machineOn = false
	c.rise.home = false
	c.parked = false
	c.nearAt = 0
	c.lowAt = 0
	c.dropLift()
	for i := range c.rise.pickerOpen {
		c.rise.pickerOpen[i], c.rise.pickerClose[i] = false, false
	}
	for i := range c.trayPending {
		c.trayPending[i] = nil
	}
	c.raise(faultf(errMotionError, "motion controller not responding (no status for %v, %d reads failed, cycle function stalled: %v)",
		c.statusAge(), c.commErrors, c.rtStalled))
}

// ---------------------------------------------------------------------------
// Station state (§7.1)
// ---------------------------------------------------------------------------

// updateStations applies the tray station inputs of this cycle: the tray-id
// selector and the two slot-state reset edges (D8).
func (c *control) updateStations() {
	c.applyProcResync()
	for i, t := range c.m.world.trays {
		// The selector is compared against what the *model* has selected, not
		// against the previous sample: a nested tick would have moved the previous
		// sample on (see the rise field), and the model's id is the honest answer
		// to "is this still the tray we are tracking".
		if c.in.trayID[i] != t.trayID {
			c.m.world.applyTrayID(t, c.in.trayID[i])
		}
		v := c.trayPending[i]
		if v == nil {
			continue
		}
		c.trayPending[i] = nil
		if t.geom == nil {
			c.m.pins.trays[i].resets.Set(c.m.pins.trays[i].resets.Get() + 1)
			// A phantom success would be worse than a refusal: with no
			// geometry there are no slots to set, and persisting the "result"
			// would clobber a record that may still be the only surviving
			// state (set tray-id before the resets).
			c.m.logger.Warn("pnptask: tray reset ignored, station has no geometry",
				"station", t.cfg.ID)
			continue
		}
		t.setAll(*v)
		c.m.pins.trays[i].resets.Set(c.m.pins.trays[i].resets.Get() + 1)
		if *v == slotEmpty {
			c.m.logger.Info("pnptask: tray declared empty",
				"station", t.cfg.ID, "slots", len(t.slots))
		} else {
			c.m.logger.Info("pnptask: tray declared full",
				"station", t.cfg.ID, "process_step", *v, "slots", len(t.slots))
		}
	}
}

// applyProcResync consumes the latched operator resync requests. Like the tray
// resets it runs from step(), so a request pressed during a job takes effect
// when that job has finished with the model.
func (c *control) applyProcResync() {
	for i, v := range c.procPending {
		if v == nil {
			continue
		}
		c.procPending[i] = nil
		ps := c.m.world.procs[i]
		ps.setHasMaterial(*v)
		c.m.pins.procs[i].resets.Set(c.m.pins.procs[i].resets.Get() + 1)
		c.m.logger.Info("pnptask: process station state set by operator",
			"station", ps.cfg.ID, "has_material", *v)
	}
}

// publish writes the outputs that simply mirror state. It runs from tick, so it
// keeps running through a homing wait or a job action — a teach pin that froze
// while the machine moved would be worse than useless.
func (c *control) publish() {
	p := c.m.pins
	p.machineIsOn.Set(c.enabled && !c.estopped)
	p.homed.Set(c.allHomed())
	p.parked.Set(c.parked && c.enabled && !c.estopped)
	// Each tray publishes against its OWN step, not the job request pin: a
	// sequencer varies the job step from leg to leg, and outputs that followed
	// it would change meaning in the middle of a cascade.
	c.trayStep = c.trayStep[:0]
	for i := range p.trays {
		c.trayStep = append(c.trayStep, int64(c.in.trayStep[i]))
	}
	c.m.world.publish(c.trayStep)

	// Position teach (D21): where each picker actually is. Targeting commands
	// (x - offset), so the picker sits at (feedback + offset). The cycle
	// function computes the pins every servo cycle from its motion snapshot
	// (PNPTASK_RT_BOUNDARY.md §6.1); the loop hands it the offset params and
	// LinearUnits. The plain pins carry mm like every float pin (D23); the -mu
	// pair carries machine units (D26) — the value the INI wants, since its
	// lengths are parsed as machine units. LinearUnits is machine units per mm.
	c.m.rt.setTeach(c.m.cfg.LinearUnits)
	c.m.rt.setTaskTimeout(c.m.pins.taskTimeout.Get())
	for i := range p.pickers {
		pk := &p.pickers[i]
		c.m.rt.setPickerOffset(i, pk.xOffset.Get(), pk.yOffset.Get())

		// What the picker is carrying. A retained record reads as empty: the
		// part is in an operator's hands, not in the gripper.
		h := c.m.world.held[i]
		pk.holds.Set(h.present)
		if h.present {
			pk.originID.Set(h.station)
		} else {
			pk.originID.Set(0)
		}
	}

	// Dead-zone clearance is NOT published here. It is computed in the servo
	// cycle by the cyclic function this module exports (deadzone_rt.go), from
	// motmod's RT-side Cartesian feedback — a value recomputed every servo
	// cycle instead of read off the loop's snapshot, for a pin that gates something
	// physically moving into the machine. Writing the pins here as well would
	// make two writers of one pin, each overwriting the other at its own rate.
}

// ---------------------------------------------------------------------------
// Homing (§6.3)
// ---------------------------------------------------------------------------

// allHomed reports whether every configured joint is homed. The snapshot may
// be up to statusStale old (a split read must not glitch this — the homed
// pin and the jog gate hang off it); a snapshot staler than that is never
// reported as homed, because this gates motion.
func (c *control) allHomed() bool {
	if !c.statusOK {
		return false
	}
	for j := 0; j < c.m.cfg.NumJoints; j++ {
		if c.status.Joints[j].Homed == 0 {
			return false
		}
	}
	return true
}

func (c *control) anyHomed() bool {
	if !c.statusOK {
		return false
	}
	for j := 0; j < c.m.cfg.NumJoints; j++ {
		if c.status.Joints[j].Homed != 0 {
			return true
		}
	}
	return false
}

func (c *control) anyHoming() bool {
	if !c.statusOK {
		return false
	}
	for j := 0; j < c.m.cfg.NumJoints; j++ {
		if c.status.Joints[j].Homing != 0 {
			return true
		}
	}
	return false
}

// ensureHomed is the job engine's entry point (§6.3): home the machine if it
// needs it and the configuration allows it. AUTOHOME = 0 with unhomed joints is
// NOT_HOMED — a refusal, not a silent home.
func (c *control) ensureHomed() error {
	if c.allHomed() {
		return nil
	}
	if !c.m.cfg.AutoHome {
		return faultf(errNotHomed, "joints are not homed and AUTOHOME is off")
	}
	return c.runHoming()
}

// runHoming runs the whole homing sequence: drop to free mode, ask motmod to
// home everything (it honors HOME_SEQUENCE itself), wait it out, and leave
// motion in coord mode — the resting mode job motion is commanded from.
func (c *control) runHoming() error {
	if c.estopped {
		return faultf(errEstop, "cannot home: estop is active")
	}
	if !c.enabled {
		return faultf(errMachineOff, "cannot home: machine is off")
	}
	c.stopJogs()
	if err := c.setMotionMode(motstat.MOTION_FREE); err != nil {
		return err
	}
	c.parked = false
	c.nearAt = 0
	c.lowAt = 0
	c.dropLift()
	// A machine that is homed already is homed again: the PLC asks for it when
	// it has reason to doubt the reference (D58). motmod's sequence unhomes a
	// joint only when its step starts, so between two steps every joint reads
	// homed with none homing -- which is what the end looks like, and the
	// status of before the command looks the same. All of them unhomed first,
	// and seen unhomed, makes it the homing of an unhomed machine.
	if c.anyHomed() {
		if err := c.m.mc.JointUnhome(-1); err != nil {
			return faultf(errHomingFailed, "unhoming before the home: %v", err)
		}
		if err := c.waitUntil(errHomingFailed, c.m.timing.motionMode, "the joints to read unhomed",
			func() bool { return c.statusOK && !c.anyHomed() }); err != nil {
			return err
		}
	}
	c.m.logger.Info("pnptask: homing all joints")
	if err := c.m.mc.JointHome(-1); err != nil {
		return faultf(errHomingFailed, "commanding home: %v", err)
	}

	// Two ways to be done: everything homed, or the sequence stopped without
	// getting there (a joint faulted, a home switch never made). Watching for
	// the second is what turns a failed home into an error the operator can
	// see now instead of a HOME_TIMEOUT one HOME_TIMEOUT later. "Stopped" must
	// hold for homingSettle: between HOME_SEQUENCE
	// groups motmod briefly reports no joint homing, and a single snapshot in
	// that handover window is not the end of the sequence.
	started := false
	var idleSince time.Duration
	timeout := time.Duration(c.m.cfg.HomeTimeout * float64(time.Second))
	err := c.waitUntil(errHomingFailed, timeout, "homing to complete", func() bool {
		switch {
		case !c.statusOK:
			return false // a stale snapshot proves nothing either way
		case c.allHomed():
			return true
		case c.anyHoming():
			started = true
			idleSince = 0
			return false
		default:
			if !started {
				return false
			}
			if idleSince == 0 {
				idleSince = c.now
			}
			c.wakeBy(idleSince + homingSettle)
			return c.now-idleSince >= homingSettle
		}
	})
	if err != nil {
		// The wait gave up, the homing has not: a drive still in its homing
		// mode can finish minutes later, and motmod's sequence would then
		// start the next joints with no command standing. In free mode the
		// abort cancels every joint's homing and the sequence with it.
		if !errors.Is(err, errStopping) {
			_ = c.m.mc.Abort()
		}
		return err
	}
	if !c.allHomed() {
		return faultf(errHomingFailed, "homing sequence ended with joints still unhomed")
	}
	c.m.logger.Info("pnptask: homing complete")
	return c.setMotionMode(motstat.MOTION_COORD)
}

// setMotionMode switches motion between free, teleop and coord and waits for
// the switch to show up in status. The command is re-sent every cycle because
// motion rejects a mode switch while it is not in position; a single send would
// simply be dropped (milltask's guards.go learned the same thing).
func (c *control) setMotionMode(want int32) error {
	deadline := c.now + c.m.timing.motionMode
	send := true
	for {
		if c.statusOK && c.status.MotionState == want {
			return nil
		}
		// Only a status sampled after the deadline that still shows the old
		// mode is a failure (see control.now) -- checked here, after the fresh
		// status was looked at, not straight after the tick that read it.
		if c.now > deadline {
			return faultf(errMotionError, "motion did not switch to mode %d within %v", want, c.m.timing.motionMode)
		}
		// Re-sent only on a status read after the last send that still shows
		// the old mode. The command's echo rings the doorbell at once, and the
		// frame read then is refused as one from before the command (rtStatus):
		// re-sending on that would refuse the next one too, and the loop would
		// never see the switch (a runtest hit exactly that, timing out).
		if !send {
			c.wakeBy(c.now + modeResend)
			if !c.tick() {
				return errStopping
			}
			if err := c.abortCheck(); err != nil {
				return err
			}
			send = c.commErrors == 0
			continue
		}
		send = false
		var err error
		switch want {
		case motstat.MOTION_FREE:
			err = c.m.mc.SetFree()
		case motstat.MOTION_TELEOP:
			err = c.m.mc.SetTeleop()
		case motstat.MOTION_COORD:
			err = c.m.mc.SetCoord()
		default:
			return faultf(errMotionError, "unknown motion mode %d", want)
		}
		if err != nil {
			return faultf(errMotionError, "switching motion to mode %d: %v", want, err)
		}
	}
}

// ---------------------------------------------------------------------------
// Manual mode (§6.4)
// ---------------------------------------------------------------------------

// jog drives the per-axis jog pins. Continuous jog is a latched command in
// motion, so this issues exactly one JogCont when a pin goes high and exactly
// one JogAbort when the reason to jog goes away.
func (c *control) jog() {
	if !c.canJog() {
		c.stopJogs()
		return
	}
	for i := range c.m.pins.jog {
		j := &c.m.pins.jog[i]
		pos, neg := c.in.jogPos[i], c.in.jogNeg[i]
		dir := 0
		switch {
		case pos && !neg:
			dir = 1
		case neg && !pos:
			dir = -1
		}
		// Both pins high is a contradictory request, and it is exactly what a
		// miswired panel produces: treat it as "no jog" rather than picking a
		// direction on the operator's behalf.
		if dir == c.jogDir[i] {
			continue
		}
		if c.jogDir[i] != 0 {
			c.stopJog(i)
		}
		if dir == 0 {
			continue
		}
		vel := c.jogVelocity(j.axis)
		if vel <= 0 {
			// jog-speed unwired or zero: nothing to command. Silent, because
			// this repeats every cycle the button is held.
			continue
		}
		// Axis (teleop) jog needs motion in teleop mode; homing left it in
		// coord, and a fresh enable leaves it in free.
		if err := c.setMotionMode(motstat.MOTION_TELEOP); err != nil {
			if !errors.Is(err, errStopping) {
				c.raise(err)
			}
			return
		}
		c.parked = false
		c.nearAt = 0
		c.lowAt = 0
		c.dropLift()
		if err := c.m.mc.JogCont(j.axis.Index, float64(dir)*vel, 1); err != nil {
			c.raise(faultf(errMotionError, "jogging axis %c: %v", j.axis.Letter, err))
			return
		}
		c.jogDir[i] = dir
	}
}

// canJog is §6.4's gate: manual mode, machine on, no estop, and homed (D18 — an
// unhomed machine has no soft limits to stop the jog at).
func (c *control) canJog() bool {
	return !c.in.autoEnable && c.enabled && !c.estopped && c.allHomed()
}

// jogVelocity is the jog-speed pin clamped to the axis maximum. The pin is a
// request from a potentiometer or a PLC word and is not to be trusted with the
// machine's limits.
func (c *control) jogVelocity(ax Axis) float64 {
	v := math.Abs(c.in.jogSpeed)
	if math.IsNaN(v) {
		return 0
	}
	if max := c.m.limits.AxisMaxVel[ax.Index]; max > 0 && v > max {
		return max
	}
	return v
}

func (c *control) stopJog(i int) {
	c.jogDir[i] = 0
	_ = c.m.mc.JogAbort(c.m.pins.jog[i].axis.Index, 1)
}

// stopJogs aborts every running jog. Called whenever a condition that permits
// jogging is lost — the pins are level-triggered, so nothing else would stop an
// axis that is jogging when the machine leaves manual mode.
func (c *control) stopJogs() {
	for i := range c.jogDir {
		if c.jogDir[i] != 0 {
			c.stopJog(i)
		}
	}
}

// clearJogState forgets the jog state without commanding motion — for the paths
// where motion has already been aborted wholesale (estop, comm loss).
func (c *control) clearJogState() {
	for i := range c.jogDir {
		c.jogDir[i] = 0
	}
}

// manualPickers is the manual open/close control. It works with the machine off
// (picker actuation is typically powered independently, D14) but not in estop,
// where the pickers have just been released on purpose.
func (c *control) manualPickers() {
	if c.estopped {
		return
	}
	for i := range c.m.pins.pickers {
		open, close := take(&c.rise.pickerOpen[i]), take(&c.rise.pickerClose[i])
		switch {
		case open && close:
			// Both edges in one cycle: a contradictory command, ignored.
			c.m.logger.Debug("pnptask: picker manual-open and manual-close in the same cycle, ignored", "picker", i)
		case open:
			c.m.pins.pickers[i].close.Set(false)
			// Whatever the picker held has been let go, so it no longer holds
			// material (D20) — but where that material came from is retained
			// (§8), because the operator opening a picker to reseat a part is
			// about to close it again on the same part. A close still waiting
			// to be judged is cancelled: it describes a grip that has just been
			// undone.
			c.manualGrip[i] = 0
			c.manualGripWarned[i] = false
			c.m.world.releaseHeld(i)
		case close:
			c.m.pins.pickers[i].close.Set(true)
			// §8: whether that grip restores the retained record depends on what
			// the gripper feedback says once it has settled, which is a few
			// cycles from now — see updateManualGrip. A picker with no record
			// is judged the same way (pre-merge review 2026-09-08): a close
			// that did grip something by hand is a loaded picker the engine
			// must not count free.
			c.m.world.reserveManualClose(i)
			if c.m.world.held[i].retained {
				c.manualGrip[i] = c.now + settleTime(c.m.pins.pickSettleTime.Get())
				c.manualGripWarned[i] = false
				c.wakeBy(c.manualGrip[i])
			}
		}
	}
}

// releaseOpenRetained ends the manual handling of §8.1 for every picker that
// is open and empty when automatic starts (D44). A retained record is a
// reservation until a manual close decides where the part went — but an
// operator who opened a picker, took the part out and switched to automatic
// has decided: the picker reports opened, its close output is low, there is
// nothing in it. Waiting for a close nobody is going to press refused every
// job with NO_FREE_PICKER, and the only way out was a close and an open on
// each picker by hand. A picker that does not report opened, or whose close
// is commanded (a manual close still being judged), keeps its reservation.
func (c *control) releaseOpenRetained() {
	for i := range c.m.world.held {
		if !c.m.world.held[i].retained || !c.in.pickerOpened[i] ||
			c.m.pins.pickers[i].close.Get() {
			continue
		}
		if station, ok := c.m.world.dropRetained(i); ok {
			c.manualGrip[i] = 0
			c.manualGripWarned[i] = false
			c.m.logger.Warn("pnptask: automatic started with a picker opened by hand, its part is taken as removed",
				"picker", i, "station", station)
		}
	}
}

// updateManualGrip judges a manual close against the gripper feedback (§8's
// manual interplay). A picker that was opened by hand keeps the station id of
// the material it let go of; closing it again on that same material has to
// restore the record, or the engine would send a loaded picker to pick.
//
// The feedback says which of the two happened: fully closed means the jaws met
// each other rather than a part, so the part is gone and the retained id with
// it. Anything in between is material, and the record comes back.
func (c *control) updateManualGrip() {
	for i := range c.manualGrip {
		if c.manualGrip[i] == 0 {
			continue
		}
		if !c.m.world.held[i].retained {
			// The record this countdown was judging is gone — an estop, a
			// restore validation, anything that cleared it. Cancelling here,
			// at the single consumer, is what keeps the pending judgement
			// consistent with the record without every clearing site having
			// to know about it.
			c.manualGrip[i] = 0
			continue
		}
		if !c.gripJudgeable(i, c.manualGrip[i]) {
			continue
		}
		c.manualGrip[i] = 0
		switch {
		case c.in.pickerOpened[i]:
			// The picker has not actuated: a slow gripper, or one with its
			// air off. The close output is still high over a retained part,
			// so the judgement is RE-ARMED rather than abandoned — dropping
			// it would leave a loaded picker the moment the gripper does
			// close, with no record and no error. Warned once per request;
			// the auto path faults the same feedback as PICKER_CLOSE_FAILED,
			// the manual path keeps the operator, who is present, informed.
			if !c.manualGripWarned[i] {
				c.manualGripWarned[i] = true
				c.m.logger.Warn("pnptask: manual close has not actuated the picker, still waiting for the grip",
					"picker", i)
			}
			c.manualGrip[i] = c.now + settleTime(c.m.pins.pickSettleTime.Get())
			c.wakeBy(c.manualGrip[i])
		case c.in.pickerClosed[i]:
			if station, ok := c.m.world.dropRetained(i); ok {
				// The close output stays high: the operator closed the picker
				// and it stays closed. Reopening it here undid every manual
				// close on an empty gripper behind the operator's back. The
				// shut jaws on a picker the engine now counts free are the
				// pick sequence's business — openForPick opens them before
				// any descent, so closeAndCheck never judges a standing close.
				c.m.logger.Info("pnptask: manual close gripped nothing, the held record is gone",
					"picker", i, "station", station)
			}
		default:
			station, ok := c.m.world.restoreHeld(i)
			switch {
			case !ok:
			case station == 0:
				// Nothing known about what the jaws closed on: the record
				// says only that the picker is loaded (holds high, origin-id
				// 0), and it stays that way until a manual open lets the
				// material go — no job can place material of unknown origin.
				c.m.logger.Warn("pnptask: manual close on a free picker gripped material of unknown origin; the picker counts occupied until it is opened by hand",
					"picker", i)
			default:
				c.m.logger.Info("pnptask: manual close gripped material, held record restored",
					"picker", i, "station", station)
			}
		}
	}
}

// ---------------------------------------------------------------------------
// Waiting, aborting, error reporting
// ---------------------------------------------------------------------------

// waitUntil ticks the control loop until cond reports true, the timeout expires
// or an abort condition fires. Every long operation waits through here, so none
// of them can survive an estop, a machine-off or a module shutdown. A
// non-positive timeout waits indefinitely (only an abort ends it).
func (c *control) waitUntil(id errorID, timeout time.Duration, what string, cond func() bool) error {
	deadline := c.now + timeout
	for {
		if cond() {
			return nil
		}
		// Judged on the frame cond() just read, not on the clock: see now.
		if timeout > 0 && c.now > deadline {
			return faultf(id, "timed out after %v waiting for %s", timeout, what)
		}
		if timeout > 0 {
			c.wakeBy(deadline + time.Nanosecond)
		}
		if !c.tick() {
			return errStopping
		}
		if err := c.abortCheck(); err != nil {
			return err
		}
	}
}

// abortCheck is the guard every wait runs each cycle. Estop and machine-off are
// the only abort sources (D16), and both tear the machine down here rather than
// leaving it to the next step(): a wait can last seconds, and an estop may not
// wait for one.
func (c *control) abortCheck() error {
	if c.in.estop {
		c.enterEstop()
		return faultf(errEstop, "estop")
	}
	if (c.enabled || c.enabling) && !c.in.machineOn {
		c.disable("machine-on dropped")
		return faultf(errMachineOff, "machine-on dropped")
	}
	if err := c.checkMotionEnabled(); err != nil {
		return err
	}
	if c.commLost() {
		return faultf(errMotionError, "motion controller stopped responding")
	}
	// A segment motmod refused from the leg feed: the error SetLine returned
	// when it went through motctl, a wake later. motmod has stopped its queue
	// (and logged why); what the leg still has in the feed is void.
	if id, status, ok := c.m.rt.takeFeedErr(); ok {
		c.m.rt.cancelFeed()
		return faultf(errMotionError, "motion refused segment %d of the leg (status %d)", id, status)
	}
	// A fault the loop did not raise ends the job or park in flight, as estop
	// does: TASK_STALLED, latched by the cycle function when this loop took
	// none of its rings for task-timeout (§7.2). The PLC has given up on the
	// job by then; a loop that recovers must not carry on with it. An
	// error-reset counted meanwhile says the same with the latch already clear
	// again: the function counts one only with a fault latched, and the loop
	// raises none during a job, so it was this one. Only a job or park:
	// enabling, homing and a jog go on under this latch as under any other.
	if c.inFlight {
		l := &c.m.rt.in.latch
		if (l.set != 0 && errorID(l.id) == errTaskStalled) || c.seen.errorReset != c.flightResets {
			// What the leg has queued stops with the job. The head stands
			// somewhere along the way: where it stayed low is not known any
			// more, and a deferred lift is not run from there.
			c.nearAt = 0
			c.lowAt = 0
			c.dropLift()
			_ = c.m.mc.Abort()
			return faultf(errTaskStalled, "the control loop stalled: no change taken for task-timeout")
		}
	}
	return nil
}

// raise latches a fault on the error pins. The first fault wins: a follow-up
// caused by the first one (an estop's abort failing a wait, say) must not
// overwrite the cause the operator needs to see. error-reset clears the latch.
func (c *control) raise(err error) {
	if err == nil || errors.Is(err, errStopping) {
		return
	}
	fault := &pnpFault{id: errMotionError, msg: err.Error()}
	var f *pnpFault
	if errors.As(err, &f) {
		fault = f
	}
	// The cycle function latches it, flag, id, station and missing in one
	// servo cycle, and keeps the first. As far as the loop's last frame tells,
	// a fault with one latched or on its way is a further one, and only
	// logged at debug level; it is sent all the same, unless one is on its way
	// (rtIO.raise).
	var missing uint8
	for i, m := range c.missing {
		if m {
			missing |= 1 << i
		}
	}
	further := c.m.rt.latched()
	c.m.rt.raise(uint32(fault.id), fault.station, missing)
	if further {
		c.m.logger.Debug("pnptask: further fault while one is latched",
			"error_id", uint32(fault.id), "error", fault.id.String(), "detail", fault.msg)
		return
	}
	c.m.logger.Error("pnptask: fault",
		"error_id", uint32(fault.id), "error", fault.id.String(),
		"station", fault.station, "detail", fault.msg)
}

// clearError is the news of an error-reset (D11): the cycle function has
// cleared the latch, with the pickers' missing flags, in the cycle of the
// press. The loop forgets its side of them.
func (c *control) clearError() {
	for i := range c.missing {
		c.missing[i] = false
	}
	c.m.logger.Debug("pnptask: error latch cleared")
}

// park is the loop's last act. A jog left running would keep the machine moving
// with nobody left to stop it, so motion is aborted and disabled — but the
// picker outputs are left alone (D14): whatever is held stays held.
func (c *control) park() {
	c.stopJogs()
	_ = c.m.mc.Abort()
	_ = c.m.mc.Disable()
	// A shutdown mid-action must not leave a fixture commanded open (D19); the
	// picker outputs stay untouched — whatever is held stays held (D14).
	for i := range c.m.pins.procs {
		c.m.pins.procs[i].release.Set(false)
	}
	c.m.pins.machineIsOn.Set(false)
	// Nobody takes the cycle function's rings any more: no stall check.
	c.m.rt.setTaskTimeout(0)
	// The last commit. Stop runs ahead of the launcher's RT barrier, but on a
	// runtime unload the function is removed right after Stop returns: the
	// loop waits here until it has carried this frame out to the pins.
	c.m.rt.commit()
	c.m.rt.waitApplied()
	c.m.logger.Debug("pnptask control loop stopped")
}
