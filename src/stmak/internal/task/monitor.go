// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motstat"
)

// monitorInterval is the polling rate for the monitoring goroutine.
// 10ms = 100Hz, matching the C milltask cycle time.
const monitorInterval = 10 * time.Millisecond

// commWatchdogTimeout is how long motion-status reads must fail consecutively
// before checkCommWatchdog faults the machine off; commWatchdogTicks is that
// timeout expressed in monitor ticks. Owned by the monitor — deliberately NOT
// the sequencer's commFailureThreshold, so retuning the wait-helper comm
// timeout cannot silently rescale this safety trip time (and vice versa).
const (
	commWatchdogTimeout = 1 * time.Second
	commWatchdogTicks   = int(commWatchdogTimeout / monitorInterval)
)

// IOFullStatus holds the fields needed by the monitor from the IO controller.
type IOFullStatus struct {
	Estop  bool
	Status int32 // IOStatusDone/Exec/Error
	Reason int32
}

// IOStatusReader can read the full IO status (estop + command status).
// Implemented by ioAdapter; optional interface tested at startup.
type IOStatusReader interface {
	GetIOFullStatus() (IOFullStatus, error)
}

// monitor runs the periodic health checks. It owns TWO goroutines:
//
//   - the safety loop (loop): external estop, motion-enabled, motion/IO
//     errors, soft limits, jog watchdog, inihal parameter changes. Nothing in
//     it dispatches commands, so its detection and signal phases can never
//     stall behind a command holding cmdMu (teardown *cleanup* serializes on
//     cmdMu, but only after the stop signals have fired).
//   - the halui loop (haluiLoop): scans halui pins and dispatches the
//     resulting commands. Dispatch is synchronous and may block on cmdMu for
//     the duration of a running command (exactly like any other UI client) —
//     which is why it must not share a goroutine with the safety checks.
//
// This is the Go equivalent of the C milltask main loop's subordinate health
// checks, with halui (a separate process there) given back its own thread.
type monitor struct {
	task   *Task
	mc     MotionConfig
	inihal *iniHal
	halui  *halUI         // nil if halui not configured
	ioStat IOStatusReader // nil if IO doesn't support status read
	stopCh chan struct{}
	doneCh chan struct{}
	// haluiDoneCh is closed when the halui loop exits (nil if halui is not
	// configured and the loop was never started).
	haluiDoneCh chan struct{}

	// Latch: suppress repeated error handling until error clears.
	errorLatched bool

	// Debounce counter for checkMotionEnabled: consecutive ticks that observed
	// motion disabled while the task state was ON. See there for why one
	// sample is not trustworthy right after a machine-on.
	motionDisabledTicks int

	// Consecutive motion-status read failures for the comm watchdog. A single
	// failure is an expected split-read; a sustained run means the motion
	// controller stopped updating shared memory (RT died / detached).
	commErrors int
}

func newMonitor(t *Task, mc MotionConfig, ih *iniHal, ioStat IOStatusReader) *monitor {
	return &monitor{
		task:   t,
		mc:     mc,
		inihal: ih,
		ioStat: ioStat,
	}
}

func (m *monitor) start() {
	m.stopCh = make(chan struct{})
	m.doneCh = make(chan struct{})
	go m.loop()
	if m.halui != nil {
		m.haluiDoneCh = make(chan struct{})
		go m.haluiLoop()
	}
}

func (m *monitor) stop() {
	if m.stopCh == nil {
		return
	}
	close(m.stopCh)
	<-m.doneCh
	if m.haluiDoneCh != nil {
		<-m.haluiDoneCh
	}
}

// loop is the safety loop: detection and stop signals only, no command
// dispatch, so it can never wedge behind a command holding cmdMu.
func (m *monitor) loop() {
	defer close(m.doneCh)

	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.tick()
		}
	}
}

// tick is one pass of the safety loop. Every reaction it starts is complete
// when it returns: the stops run their whole teardown here (errorStop,
// checkEstop), so a caller that ticks by hand sees the outcome at once.
func (m *monitor) tick() {
	m.checkEstop()
	// One motion-status read per tick, shared by the three checks: a
	// GetStatus is a full shared-memory copy + cgo conversion of the entire
	// motion status, and per-check reads tripled that cost while letting the
	// checks disagree about liveness within one tick.
	if m.task.status != nil {
		ms, err := m.task.status.GetStatus()
		m.checkCommWatchdog(err)
		m.checkMotionEnabled(ms, err)
		m.checkMotionErrors(ms, err)
	}
	m.checkJogWatchdog()
	if m.inihal != nil {
		if err := m.inihal.check(m.mc); err != nil {
			m.task.logger.Warn("inihal parameter push failed", "err", err)
		}
	}
}

// haluiLoop scans halui pins and dispatches the resulting commands, then
// mirrors task state back to the output pins. A dispatched command can block
// on cmdMu like any UI client's would — that only delays the next pin scan,
// never the safety loop. Note the consequence: halui's soft pins (including
// estop-activate) are serviced with UI-command latency; the hard estop path
// is emc-enable-in, which the safety loop's checkEstop watches independently.
func (m *monitor) haluiLoop() {
	defer close(m.haluiDoneCh)

	ticker := time.NewTicker(monitorInterval)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.haluiTick()
		}
	}
}

// haluiTick is one pass of the halui loop: scan the pins, dispatch, mirror.
func (m *monitor) haluiTick() {
	m.halui.check(m.task)
	m.halui.updateOutputs(m.task)
}

// checkEstop polls the IO controller for external estop.
// This implements the equivalent of 2.9's determineState() for the estop
// axis: the internal state is always derived from emc-enable-in.
// If estop is asserted and machine is not already in estop state,
// force full shutdown (matching C milltask behavior).
// If estop is cleared and machine is in estop state, transition to
// estop-reset (matching determineState() returning ESTOP_RESET).
//
// Only a current sample counts: one taken while no request of task's own was
// moving user-enable-out (enableOutState.gen). A request in flight is
// committed by its owner -- a commanded estop is not an external one -- and a
// sample from before a request says nothing about the pin after it.
func (m *monitor) checkEstop() {
	if m.ioStat == nil {
		return
	}
	t := m.task

	t.mu.Lock()
	estop, ok := t.sampleCurrentLocked(m.ioStat)
	if !ok {
		t.mu.Unlock()
		return // a request in flight is committed by its owner; next tick
	}
	phase := t.enableOut.phase
	t.noteEnableInLocked(estop)

	if !estop {
		// emc-enable-in is HIGH — estop cleared.
		// If we're in StateEstop, transition to EstopReset
		// (matching 2.9's determineState() which returns ESTOP_RESET
		// when io.aux.estop is false and motion is disabled).
		// This holds even while task's last request was estop: with
		// emc-enable-in not following user-enable-out (or not yet), the state
		// shows estop-reset as in 2.9, and an estop reset still sends the
		// estop-off (setState).
		if t.state == StateEstop {
			t.state = StateEstopReset
			t.mu.Unlock()
			t.logger.Info("estop cleared by emc-enable-in — state now estop-reset")
		} else {
			t.mu.Unlock()
		}
		return
	}

	// External estop asserted — check if we need to react.
	if t.state == StateEstop {
		t.mu.Unlock()
		return // already in estop, nothing to do
	}
	wasEnabled := t.state == StateOn
	// Commit the ENTIRE observable transition in this one hold, like the
	// sibling setState(ESTOP) path — a reader must never see state=Estop
	// with interpState still Reading and a populated MDI queue. (The values
	// are provisional against a still-draining sequencer; the authoritative
	// re-commit happens after the StartSequencer join below.)
	t.state = StateEstop
	t.interpState = InterpIdle
	t.execState = ExecDone
	t.mdiQueue = t.mdiQueue[:0]
	t.taskCommand = ""
	t.mdiGen++ // invalidate any pending finishMDI (R2)
	t.stepping = false
	t.floodOn = false
	t.mistOn = false
	// Latch the estop on user-enable-out, so the machine stays in estop until
	// an estop reset, when it drops an enable that task requested and saw
	// come up (enableUp), or takes down a machine that was on. A low that may
	// be task's own estop request arriving late, or a reset requested since
	// and not yet answered, is left alone: latching it would override that
	// reset. The request is ordered before any later one (beginEnableOutLocked
	// does not wait here: gen was even and has not moved).
	latch := phase == enableUp || (wasEnabled && !phase.estopRequested())
	if latch {
		t.beginEnableOutLocked(true)
	}
	t.mu.Unlock()

	if latch {
		_ = t.io.EstopOn()
		t.mu.Lock()
		t.endEnableOutLocked()
		t.mu.Unlock()
	}

	if !wasEnabled {
		// Machine was already off (EstopReset/Off) — emc-enable-in going
		// low is expected (e.g. HW drops it when motion is disabled).
		// Just transition the state, matching 2.9's determineState() which
		// returns ESTOP without any side effects. Logged because this is
		// the one estop path with no teardown to make it visible — a stat
		// reader that suddenly sees STATE_ESTOP needs this breadcrumb.
		t.logger.Info("emc-enable-in low while machine off — state now estop")
		return
	}

	// Machine was ON — this is a real external estop event.
	t.logger.Warn("external estop detected — forcing shutdown")

	// Full estop-off teardown, shared with commanded estop/off (machineShutdown)
	// so this can no longer drift from it (it previously omitted the lube-off and
	// the endpoint re-synch). Signal phase runs WITHOUT cmdMu so the machine
	// stops even while a command holds the lock (the seqAbort close unblocks a
	// command stuck in EnqueueCmd backpressure); the interp-reset cleanup runs
	// WITH cmdMu so it cannot race a command that owns the interpreter.
	o := fullShutdownOpts(emcAbortAuxEstop, "external estop")
	t.stopSignals(o)

	t.cmdMu.Lock()
	t.finishShutdown(o)
	t.cmdMu.Unlock()

	t.operatorError("External E-Stop asserted")
}

// errorStop is the shared trip body of the monitor error checks
// (checkMotionEnabled, checkMotionErrors, checkCommWatchdog): abort motion+IO,
// stop spindles, and latch ExecError — but leave coolant/lube/homing untouched
// (an error stop is not a full off; a following error must not lose the home
// reference). It is a no-op (returns false) unless the machine is ON; the
// check is atomic with the provisional commit, so a racing SetState cannot
// slip between them. setEstopReset selects whether the task also drops to
// StateEstopReset (motion self-disable, comm loss) or stays ON (motion/IO
// error). report emits the check-specific log/operator messages — after the
// ON gate, so it fires only when the stop really happens.
//
// The commit under mu is provisional (a still-draining sequencer may
// overwrite it); the signal phase runs WITHOUT cmdMu (the seqAbort close is
// what unblocks a command stuck holding cmdMu in EnqueueCmd backpressure —
// see checkEstop / stopSignals), and finishShutdown re-commits the
// authoritative terminal state under cmdMu after the StartSequencer join.
// ExecError stays latched until the next estop-reset / off→on clears it.
func (m *monitor) errorStop(o shutdownOpts, setEstopReset bool, report func()) bool {
	m.task.mu.Lock()
	if m.task.state != StateOn {
		m.task.mu.Unlock()
		return false
	}
	if setEstopReset {
		m.task.state = StateEstopReset
	}
	m.task.interpState = InterpIdle
	m.task.mdiQueue = m.task.mdiQueue[:0]
	m.task.taskCommand = ""
	m.task.mdiGen++ // invalidate any pending finishMDI (R2)
	m.task.stepping = false
	m.task.mu.Unlock()

	report()

	m.task.stopSignals(o)

	m.task.cmdMu.Lock()
	defer m.task.cmdMu.Unlock()
	m.task.finishShutdown(o)
	return true
}

// checkMotionEnabled detects when motion has disabled itself (e.g. due to
// following error, amp fault, limit switch). This mirrors the old milltask's
// determineState() which checked traj.enabled every cycle and transitioned
// the task from ON to ESTOP_RESET when motion was no longer enabled.
// ms/err are the tick's shared status read (see loop).
func (m *monitor) checkMotionEnabled(ms motstat.MotionStatus, err error) {
	if err != nil {
		return // split-read, skip this cycle (sustained failure: comm watchdog)
	}

	if ms.Enabled != 0 {
		m.motionDisabledTicks = 0
		return // motion still enabled, nothing to do
	}

	m.task.mu.Lock()
	on := m.task.state == StateOn
	m.task.mu.Unlock()
	if !on {
		m.motionDisabledTicks = 0
		return
	}

	// Debounce: SetState(ON) now settles on a published Enabled=1 before
	// committing state=ON (waitMotionEnabledStatus), so the historical
	// machine-on window — fresh state=ON paired with a stale Enabled=0 sample,
	// observed as flaky remap tests — is closed at the source. The debounce is
	// retained as defense in depth: a real self-disable (following error, amp
	// fault, limit, external enable drop) latches in motmod until task
	// re-enables, so requiring consecutive samples one monitorInterval apart
	// loses nothing — it only adds 2 ticks (20 ms) of detection latency,
	// comparable to the classic 2.9 task-cycle granularity.
	m.motionDisabledTicks++
	if m.motionDisabledTicks < 3 {
		return
	}
	m.motionDisabledTicks = 0

	// Motion disabled itself while the task believed the machine was on — an
	// unexpected disable (hard limit, following error, amp fault, watchdog, or
	// an external enable drop). Drop to EstopReset and latch ExecError so the
	// interruption is visible rather than a plain ExecDone that reads like a
	// clean stop. (A deliberate off goes through SetState, which sets state !=
	// StateOn first, so this path is never reached for a normal stop; a
	// SetState racing the trip is excluded by errorStop's atomic re-check.)
	// The specific cause is reported separately via the motion module's
	// operator-error message.
	o := shutdownOpts{abortReason: emcAbortTaskStateNotOn, terminalExec: ExecError, reason: "motion disabled"}
	m.errorStop(o, true, func() {
		m.task.logger.Warn("motion disabled — switching machine off")
	})
}

// checkMotionErrors polls motion status for motion and IO errors.
// ms/err are the tick's shared status read (see loop).
//
// Deliberately silent about soft limits, unlike C milltask.  motmod already
// reports the trip and names the joint and the limit value it exceeded; "On
// Soft Limit" adds nothing to that.  Its companion "Identity kinematics are
// MISCONFIGURED" fired on every soft-limit event under identity kins, but the
// condition it names — joint limits tighter than the axis limits the planner
// clamps to — is checked against the actual numbers at startup by
// ccValidateIdentityKinsLimits.  A blanket runtime accusation that also fires
// when the machine was simply pushed out of range by hand only teaches
// operators to ignore the panel.
func (m *monitor) checkMotionErrors(ms motstat.MotionStatus, err error) {
	if err != nil {
		return // split-read, skip this cycle (sustained failure: comm watchdog)
	}

	// Check motion error (any non-OK command status or Error bit set by control loop).
	motionError := ms.CommandStatus >= 2 || ms.Error != 0

	// Check IO error.
	var ioError bool
	if m.ioStat != nil {
		if ioSt, err := m.ioStat.GetIOFullStatus(); err == nil {
			ioError = ioSt.Status == IOStatusError && ioSt.Reason <= 0
		}
	}

	if !motionError && !ioError {
		// Error cleared — release latch so we can detect the next error.
		m.errorLatched = false
		return
	}

	// Don't re-trigger if we already handled this error.
	if m.errorLatched {
		return
	}

	// Error stop, staying ON (matches C++ EMC_TASK_EXEC_ERROR); latch only
	// when it actually tripped so a not-ON observation doesn't eat the latch.
	o := shutdownOpts{abortReason: emcAbortMotionOrIoRcsError, terminalExec: ExecError, reason: "motion/IO error"}
	if m.errorStop(o, false, func() {
		if motionError && ms.OnSoftLimit == 0 {
			m.task.logger.Error("motion error detected — aborting")
			// The specific error message (e.g. "joint N following error") is
			// reported by the motion module with STMAK_LOG_OPER and forwarded
			// to the operator message list through the log error hook.
		}
		if ioError {
			m.task.logger.Error("IO error detected — aborting")
		}
	}) {
		m.errorLatched = true
	}
}

// checkCommWatchdog faults the machine when the motion controller stops
// responding. The other status checks (checkMotionEnabled, checkMotionErrors)
// silently skip a cycle when GetStatus returns an error, treating it as a
// transient split-read — correct for one sample, but a *sustained* run of read
// failures means motmod is no longer updating shared memory (RT crashed or
// detached) and the machine would otherwise keep "running" blind against stale
// status. This is stratuMAK's analogue of 2.9's loss of the motion NML heartbeat.
//
// A good read resets the counter, so the commWatchdogTicks consecutive
// failures required (commWatchdogTimeout ≈ 1 s) can only be reached by a
// real outage, never by the occasional split-read. On trip it forces the same
// error-stop as an unexpected motion-disable (abort motion+IO, stop spindles,
// latch ExecError, leave coolant/lube/homing), and reports the cause.
// err is the tick's shared status read result (see loop).
func (m *monitor) checkCommWatchdog(err error) {
	if err == nil {
		m.commErrors = 0
		return
	}
	m.commErrors++
	if m.commErrors < commWatchdogTicks {
		return
	}
	m.commErrors = 0

	o := shutdownOpts{abortReason: emcAbortMotionOrIoRcsError, terminalExec: ExecError, reason: "motion comm lost"}
	m.errorStop(o, true, func() {
		m.task.logger.Error("motion controller not responding — forcing machine off")
		m.task.operatorError("Motion controller not responding")
	})
}

// checkJogWatchdog stops continuous jogs that haven't been refreshed
// within jogTimeout. This prevents runaway jogs if a client disconnects.
func (m *monitor) checkJogWatchdog() {
	now := time.Now()
	t := m.task

	t.mu.Lock()
	defer t.mu.Unlock()

	for i := range t.activeJogs {
		j := &t.activeJogs[i]
		if !j.active || j.fromHAL {
			continue
		}
		if now.Sub(j.lastSeen) > jogTimeout {
			j.active = false
			isTeleop := j.isTeleop // copy — j points into state mutated under mu
			t.mu.Unlock()
			_ = t.motion.JogAbort(int32(i), isTeleop)
			t.logger.Warn("jog watchdog: stopped expired jog", "axis_or_joint", i)
			t.mu.Lock()
		}
	}
}
