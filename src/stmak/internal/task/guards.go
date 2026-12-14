// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"fmt"
	"time"
)

// Guard errors returned when a command is rejected due to state/mode.
var (
	ErrNotOn     = fmt.Errorf("machine not on")
	ErrWrongMode = fmt.Errorf("wrong mode for command")
	ErrEstop     = fmt.Errorf("machine in estop")
	ErrBusy      = fmt.Errorf("interpreter busy")
	ErrNoProgram = fmt.Errorf("no program loaded")
	ErrNotHomed  = fmt.Errorf("not homed")
)

// requireOnQuiet checks that the machine is powered on WITHOUT surfacing an
// operator error. Hot-path commands where a refusal must stay silent — jog,
// which fires on key-repeat and would otherwise flood the panel — use this
// directly; requireOn adds the operator message for the rest.
func (t *Task) requireOnQuiet() error {
	if t.state != StateOn {
		return fmt.Errorf("%w: state is %s", ErrNotOn, t.state)
	}
	return nil
}

// requireOn checks that the machine is powered on and, on failure, tells the
// operator why. The operator-error channel is the authoritative error surface
// (the REST status is control-flow only, logged to stderr), so a refused
// command that returned bare would be invisible on the panel.
func (t *Task) requireOn() error {
	if err := t.requireOnQuiet(); err != nil {
		t.operatorError("Machine must be ON")
		return err
	}
	return nil
}

// canSwitchMode reports whether a switch to the required mode would be
// accepted, without performing it: always when already in that mode, otherwise
// only while the interpreter is idle and no joint is homing. This is the
// reject half of ensureMode, shared with the command preflights so both
// evaluate identical conditions. Must be called with t.mu held.
func (t *Task) canSwitchMode(required TaskMode) error {
	if t.mode == required {
		return nil
	}
	// Cannot switch mode while interpreter is active.
	if t.interpState != InterpIdle {
		return fmt.Errorf("%w: interpreter busy, cannot switch to %s", ErrBusy, required)
	}
	// Cannot switch mode while homing is in progress.
	if t.anyJointHoming() {
		return fmt.Errorf("%w: homing in progress", ErrBusy)
	}
	return nil
}

// ensureMode switches to the required mode if safe (interpreter idle), or
// returns nil if already in the right mode. This replaces client-side
// ensure_mode() calls — the server decides whether a mode switch is allowed.
// The previous mode is saved for transactional restore after command completion.
// Must be called with t.mu held. May temporarily unlock t.mu for I/O.
func (t *Task) ensureMode(required TaskMode) error {
	if err := t.canSwitchMode(required); err != nil {
		return err
	}
	if t.mode == required {
		// Task mode alone does not say motion is still coordinated: a jog
		// issued while in MDI/AUTO switches motion to teleop/free and leaves
		// the task mode alone, and every MDI line after it would then fail
		// with "need to be enabled, in coord mode".
		if required == ModeMDI || required == ModeAuto {
			return t.ensureCoordLocked()
		}
		return nil
	}
	// Save previous mode for transactional restore (only first switch in a tx).
	if !t.modeTx {
		t.modeBeforeTx = t.mode
		t.modeTx = true
	}
	// Perform the mode switch inline (same logic as SetMode but already holding
	// mu). The light modeAbortLocked (2.9 emcTaskAbort) is essential here: this
	// transactional switch runs on EVERY MDI when the resting mode differs, and
	// the full abort's spindle/IO/coolant stop would kill a spindle the
	// previous MDI just started.
	switch required {
	case ModeManual:
		t.modeAbortLocked()
		t.mode = ModeManual
		t.mu.Unlock()
		_ = t.motion.SetFree()
		t.waitMotionFree()
		t.mu.Lock()
	case ModeMDI, ModeAuto:
		t.modeAbortLocked()
		if err := t.switchToCoordLocked(required); err != nil {
			return err
		}
	default:
		return fmt.Errorf("%w: unknown mode %d", ErrWrongMode, required)
	}
	return nil
}

// restoreModeTx restores the mode saved by ensureMode after a transactional
// command sequence completes. Must be called with t.mu held.
// May temporarily unlock t.mu for I/O.
func (t *Task) restoreModeTx() {
	if !t.modeTx {
		return
	}
	t.modeTx = false
	target := t.modeBeforeTx
	if t.mode == target {
		return
	}
	// Perform restore (same as ensureMode switch but no save).
	switch target {
	case ModeManual:
		t.mode = ModeManual
		t.mu.Unlock()
		if t.allHomed() {
			_ = t.motion.SetTeleop()
			t.waitMotionTeleop()
		} else {
			_ = t.motion.SetFree()
			t.waitMotionFree()
		}
		t.mu.Lock()
	case ModeMDI, ModeAuto:
		if err := t.switchToCoordLocked(target); err != nil {
			// Not fatal here: task stays in the mode the transaction ran
			// in, and the next MDI/AUTO command re-enters coordinated mode
			// or reports the failure to the operator.
			t.logger.Warn("mode restore", "mode", target, "err", err)
		}
	}
}

// defaultCoordSwitchTimeout bounds how long a command waits for motion to enter
// coordinated mode. Motion makes the switch only in position, so this covers
// a jog still running out (plus the jerk-filter window) when an MDI arrives.
const defaultCoordSwitchTimeout = 2 * time.Second

// errNotCoord is returned when motion did not enter coordinated mode.
var errNotCoord = fmt.Errorf("motion did not enter coordinated mode (axis still moving?)")

// errCoordAborted is returned when an abort ended the wait for coordinated mode.
var errCoordAborted = fmt.Errorf("mode switch aborted")

// switchToCoordLocked commits task mode MDI/AUTO and puts motion into
// coordinated mode, re-synching the idle interpreter to the machine position
// (motion moved, or a jog ran, since it last looked). It is the one place a
// switch to MDI/AUTO happens: SetMode, the transactional ensureMode and its
// restore, and the re-entry after a jog in MDI/AUTO all go through it.
//
// When motion does not make the switch the task mode is rolled back: stat,
// the halui mode pins and the jog rules must never claim MDI/AUTO while
// motion is in teleop or free.
// Must be called with t.mu held. Unlocks t.mu for I/O and re-locks it.
func (t *Task) switchToCoordLocked(mode TaskMode) error {
	prev := t.mode
	t.mode = mode
	// Synch only while the interpreter is idle — a re-assertion of the
	// current mode during a run must not touch the producer-owned interp.
	canSynch := t.interp != nil && !t.programBusy()
	t.mu.Unlock()
	err := t.enterCoord()
	if canSynch {
		t.canon.syncEndPointFromMachine()
		_ = t.interp.Synch()
	}
	t.mu.Lock()
	if err != nil {
		t.mode = prev
	}
	return err
}

// enterCoord requests coordinated mode and, with motion enabled, waits until
// motion has actually entered it. Motion drops a switch it cannot make yet
// (not in position), so a fire-and-forget SetCoord can leave motion in teleop
// or free while task believes it is in MDI/AUTO. While motion is disabled
// (ESTOP/OFF — SetMode is accepted there) nothing moves to wait for; the
// request is sent and the next MDI/AUTO command re-checks it. The same goes
// for motion going off during the wait. An abort ends the wait at once: it
// takes cmdMu next and must not queue behind the rest of the timeout.
// Must be called with t.mu NOT held.
func (t *Task) enterCoord() error {
	abortSeq := t.abortSeq.Load()
	_ = t.motion.SetCoord()
	if t.status == nil {
		return nil
	}
	return t.waitMotionCoord(abortSeq)
}

// ensureCoordLocked puts motion back into coordinated mode when task is
// already in MDI/AUTO but motion is not (a jog in between).
// Must be called with t.mu held. May temporarily unlock t.mu for I/O.
func (t *Task) ensureCoordLocked() error {
	if t.status == nil {
		return nil
	}
	ms, err := t.status.GetStatus()
	if err != nil || ms.Enabled == 0 || (ms.Coord != 0 && ms.Teleop == 0) {
		return nil
	}
	return t.switchToCoordLocked(t.mode)
}

// waitMotionCoord waits until motion is in coordinated mode (up to
// coordSwitchTimeout), re-sending SetCoord while it is not. It returns nil
// as well when motion is, or goes, disabled (or its status is unreadable):
// nothing moves to wait for. errCoordAborted ends the wait when an abort was
// signalled after abortSeq was read, errNotCoord when the timeout runs out.
func (t *Task) waitMotionCoord(abortSeq uint64) error {
	deadline := time.Now().Add(t.coordSwitchTimeout())
	for {
		ms, err := t.status.GetStatus()
		if err != nil || ms.Enabled == 0 || (ms.Coord != 0 && ms.Teleop == 0) {
			return nil
		}
		if t.abortSeq.Load() != abortSeq {
			return errCoordAborted
		}
		if time.Now().After(deadline) {
			return errNotCoord
		}
		_ = t.motion.SetCoord()
		time.Sleep(t.pollInterval())
	}
}

// waitMotionFree polls motion status until the motion controller is in FREE
// mode (not coord and not teleop). Must be called WITHOUT t.mu held.
func (t *Task) waitMotionFree() {
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ms, err := t.status.GetStatus()
		if err == nil && ms.Coord == 0 && ms.Teleop == 0 {
			return
		}
		// Retry sending SetFree (motion may have rejected due to !INPOS,
		// e.g. a teleop jog still running out).
		_ = t.motion.SetFree()
		time.Sleep(t.pollInterval())
	}
}

// waitMotionTeleop waits until motion is in teleop mode (up to 500ms).
// Retries sending SetTeleop if motion hasn't switched (e.g. wasn't INPOS).
func (t *Task) waitMotionTeleop() bool {
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		ms, err := t.status.GetStatus()
		if err == nil && ms.Teleop != 0 {
			return true
		}
		// Retry sending SetTeleop (motion may have rejected due to !INPOS).
		_ = t.motion.SetTeleop()
		time.Sleep(t.pollInterval())
	}
	return false
}

// requireNotEstop checks that we are not in estop.
func (t *Task) requireNotEstop() error {
	if t.state == StateEstop {
		t.operatorError("Machine is in E-STOP")
		return ErrEstop
	}
	return nil
}

// requireInterpIdle checks that the interpreter is idle (for jog-while-idle).
func (t *Task) requireInterpIdle() error {
	if t.interpState != InterpIdle {
		return ErrBusy
	}
	return nil
}

// requireProgram checks that a program file is loaded (for AUTO RUN).
func (t *Task) requireProgram() error {
	if !t.programOpen {
		t.operatorError("No program loaded")
		return ErrNoProgram
	}
	return nil
}

// validSpindle validates a spindle index against the CONFIGURED spindle count —
// the authoritative range check that the IDL @min/@max bound (a fixed
// EMCMOT_MAX_SPINDLES literal) cannot make because it does not know numSpindles.
// It covers every transport (REST/WS/halui). spindle_num -1 is the all-spindles
// broadcast, accepted only when allowBroadcast is true. numSpindles is immutable
// after config load, so no lock is needed (like the numJoints guards).
func (t *Task) validSpindle(spindleNum int32, allowBroadcast bool) error {
	if spindleNum == -1 && allowBroadcast {
		return nil
	}
	if spindleNum < 0 || int(spindleNum) >= t.numSpindles {
		return fmt.Errorf("spindle number %d out of range [0,%d)", spindleNum, t.numSpindles)
	}
	return nil
}

// allHomed returns true if all joints are homed.
func (t *Task) allHomed() bool {
	ms, err := t.status.GetStatus()
	if err != nil {
		return false
	}
	for j := 0; j < t.numJoints; j++ {
		if ms.Joints[j].Homed == 0 {
			return false
		}
	}
	return true
}

// anyJointHoming returns true if any joint is currently in a homing sequence.
func (t *Task) anyJointHoming() bool {
	if t.status == nil {
		return false
	}
	ms, err := t.status.GetStatus()
	if err != nil {
		return false
	}
	for j := 0; j < t.numJoints; j++ {
		if ms.Joints[j].Homing != 0 {
			return true
		}
	}
	return false
}

// requireHomed checks that all joints are homed (unless NO_FORCE_HOMING is set).
func (t *Task) requireHomed() error {
	if t.noForceHoming {
		return nil
	}
	if !t.allHomed() {
		return ErrNotHomed
	}
	return nil
}

// canJog returns true if jogging is allowed in current state.
// Jogging is allowed in MANUAL mode, or in AUTO/MDI when interpreter is idle.
//
// Every reject here is intentionally SILENT (no operatorError): jog is a
// hot-path command (key-repeat, continuous jog) and an operator message per
// refused jog would flood the panel. The quiet requireOn variant, the bare
// requireInterpIdle, and the bare ErrWrongMode below are all deliberate.
func (t *Task) canJog() error {
	if err := t.requireOnQuiet(); err != nil {
		return err
	}
	switch t.mode {
	case ModeManual:
		return nil
	case ModeAuto, ModeMDI:
		// Allow jog while idle (not running a program or MDI)
		return t.requireInterpIdle()
	default:
		return ErrWrongMode
	}
}

// externalOffsetApplied checks if external offsets are currently applied.
// Must be called with t.mu held (reads t.status which is immutable after init,
// but the check itself is a motion status read).
func (t *Task) externalOffsetApplied() bool {
	if t.status == nil {
		return false
	}
	ms, err := t.status.GetStatus()
	if err != nil {
		return false
	}
	return ms.ExternalOffsetsApplied != 0
}
