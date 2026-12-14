// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"errors"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/motstat"
	"path/filepath"

	"github.com/stratuMAK/stratumak/src/stmak/internal/pathres"
)

// mockMotion implements MotionController for testing.
// lastCall is written from concurrent goroutines (signal-class task paths run
// concurrently with serialized commands by design), so writes are locked.
type mockMotion struct {
	mu       sync.Mutex
	lastCall string
	calls    []string
	// Scale values as motion received them, so a test can assert on what was
	// actually sent and not merely that a call happened.
	feedScale    float64
	rapidScale   float64
	spindleScale float64
	velLimit     float64
	// Motion mode as the last SetCoord/SetTeleop/SetFree left it, reported
	// back through a mockStatus linked to this mock: task waits for motion
	// to actually enter coordinated mode.
	coord, teleop int32
}

func (m *mockMotion) mode() (coord, teleop int32) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.coord, m.teleop
}

func (m *mockMotion) setMode(call string, coord, teleop int32) error {
	m.setCall(call)
	m.mu.Lock()
	m.coord, m.teleop = coord, teleop
	m.mu.Unlock()
	return nil
}

func (m *mockMotion) scales() (feed, rapid, spindle, vel float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.feedScale, m.rapidScale, m.spindleScale, m.velLimit
}

func (m *mockMotion) setCall(s string) {
	m.mu.Lock()
	m.lastCall = s
	m.calls = append(m.calls, s)
	m.mu.Unlock()
}

func (m *mockMotion) last() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastCall
}

// hasCall reports whether the named motion call was ever made.
func (m *mockMotion) hasCall(s string) bool {
	return m.countCall(s) > 0
}

// countCall returns how many times the named motion call was made.
func (m *mockMotion) countCall(s string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c == s {
			n++
		}
	}
	return n
}

func (m *mockMotion) SetLine(Pose, float64, float64, float64, int32, int32, float64, int32) error {
	m.setCall("SetLine")
	return nil
}
func (m *mockMotion) SetCircle(Pose, Cartesian, Cartesian, int32, float64, float64, float64, int32, int32, float64) error {
	return nil
}
func (m *mockMotion) Probe(Pose, float64, float64, float64, int32, uint8, int32, float64) error {
	return nil
}
func (m *mockMotion) ClearProbeFlags() error { m.setCall("ClearProbeFlags"); return nil }
func (m *mockMotion) RigidTap(Pose, float64, float64, float64, float64, int32, float64) error {
	return nil
}
func (m *mockMotion) Abort() error     { m.setCall("Abort"); return nil }
func (m *mockMotion) Pause() error     { m.setCall("Pause"); return nil }
func (m *mockMotion) Resume() error    { m.setCall("Resume"); return nil }
func (m *mockMotion) Step(int32) error { m.setCall("Step"); return nil }
func (m *mockMotion) Reverse() error   { m.setCall("Reverse"); return nil }
func (m *mockMotion) Forward() error   { m.setCall("Forward"); return nil }
func (m *mockMotion) SetFree() error   { return m.setMode("SetFree", 0, 0) }
func (m *mockMotion) SetCoord() error  { return m.setMode("SetCoord", 1, 0) }
func (m *mockMotion) SetTeleop() error { return m.setMode("SetTeleop", 0, 1) }
func (m *mockMotion) Enable() error    { m.setCall("Enable"); return nil }
func (m *mockMotion) Disable() error   { m.setCall("Disable"); return nil }
func (m *mockMotion) JogCont(int32, float64, int32) error {
	m.setCall("JogCont")
	return nil
}
func (m *mockMotion) JogIncr(int32, float64, float64, int32) error {
	m.setCall("JogIncr")
	return nil
}
func (m *mockMotion) JogAbs(int32, float64, float64, int32) error {
	m.setCall("JogAbs")
	return nil
}
func (m *mockMotion) JogAbort(int32, int32) error {
	m.setCall("JogAbort")
	return nil
}
func (m *mockMotion) SpindleOn(int32, float64, float64, float64, int32) error {
	m.setCall("SpindleOn")
	return nil
}
func (m *mockMotion) SpindleOff(int32) error                    { m.setCall("SpindleOff"); return nil }
func (m *mockMotion) SpindleOrient(int32, float64, int32) error { return nil }
func (m *mockMotion) SpindleIncrease(int32) error               { m.setCall("SpindleIncrease"); return nil }
func (m *mockMotion) SpindleDecrease(int32) error               { m.setCall("SpindleDecrease"); return nil }
func (m *mockMotion) SpindleBrakeEngage(int32) error            { m.setCall("SpindleBrakeEngage"); return nil }
func (m *mockMotion) SpindleBrakeRelease(int32) error           { m.setCall("SpindleBrakeRelease"); return nil }
func (m *mockMotion) SetSpindleScale(_ int32, scale float64) error {
	m.setCall("SetSpindleScale")
	m.mu.Lock()
	m.spindleScale = scale
	m.mu.Unlock()
	return nil
}
func (m *mockMotion) SetFeedScale(scale float64) error {
	m.setCall("SetFeedScale")
	m.mu.Lock()
	m.feedScale = scale
	m.mu.Unlock()
	return nil
}
func (m *mockMotion) SetRapidScale(scale float64) error {
	m.setCall("SetRapidScale")
	m.mu.Lock()
	m.rapidScale = scale
	m.mu.Unlock()
	return nil
}
func (m *mockMotion) SetMaxFeedOverride(float64) error      { return nil }
func (m *mockMotion) FeedScaleEnable(int32) error           { return nil }
func (m *mockMotion) SpindleScaleEnable(int32, int32) error { return nil }
func (m *mockMotion) AdaptiveFeedEnable(int32) error        { return nil }
func (m *mockMotion) FeedHoldEnable(int32) error            { return nil }
func (m *mockMotion) TapCycleEnable(int32) error            { return nil }
func (m *mockMotion) OverrideLimits(int32) error            { m.setCall("OverrideLimits"); return nil }
func (m *mockMotion) JointHome(int32) error                 { m.setCall("JointHome"); return nil }
func (m *mockMotion) JointUnhome(int32) error               { m.setCall("JointUnhome"); return nil }
func (m *mockMotion) SetVel(float64) error                  { return nil }
func (m *mockMotion) SetVelLimit(v float64) error {
	m.setCall("SetVelLimit")
	m.mu.Lock()
	m.velLimit = v
	m.mu.Unlock()
	return nil
}
func (m *mockMotion) SetAcc(float64) error                         { return nil }
func (m *mockMotion) SetTermCond(int32, float64) error             { return nil }
func (m *mockMotion) SetOffset(Pose) error                         { return nil }
func (m *mockMotion) SetDebug(int32) error                         { m.setCall("SetDebug"); return nil }
func (m *mockMotion) SetDout(int32, int32) error                   { return nil }
func (m *mockMotion) SetDoutSynched(int32, int32, int32) error     { return nil }
func (m *mockMotion) SetAout(int32, float64) error                 { return nil }
func (m *mockMotion) SetAoutSynched(int32, float64, float64) error { return nil }
func (m *mockMotion) SetSpindlesync(float64, int32) error          { return nil }

// mockIO implements IOController and IOStatusReader for testing.
type mockIO struct {
	mu       sync.Mutex
	lastCall string
}

func (m *mockIO) setCall(s string) {
	m.mu.Lock()
	m.lastCall = s
	m.mu.Unlock()
}

func (m *mockIO) last() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lastCall
}

func (m *mockIO) CoolantFloodOn() error     { m.setCall("FloodOn"); return nil }
func (m *mockIO) CoolantFloodOff() error    { m.setCall("FloodOff"); return nil }
func (m *mockIO) CoolantMistOn() error      { m.setCall("MistOn"); return nil }
func (m *mockIO) CoolantMistOff() error     { m.setCall("MistOff"); return nil }
func (m *mockIO) LubeOn() error             { m.setCall("LubeOn"); return nil }
func (m *mockIO) LubeOff() error            { m.setCall("LubeOff"); return nil }
func (m *mockIO) ToolPrepare(int32) error   { return nil }
func (m *mockIO) ToolLoad() error           { return nil }
func (m *mockIO) ToolUnload() error         { return nil }
func (m *mockIO) ToolStartChange() error    { return nil }
func (m *mockIO) ToolSetNumber(int32) error { return nil }
func (m *mockIO) ToolSetOffset(int32, int32, float64, float64, float64, float64, float64, float64, float64, float64, float64, float64, float64, float64, int32) error {
	return nil
}
func (m *mockIO) ToolLoadTable(string) error       { return nil }
func (m *mockIO) EstopOn() error                   { m.setCall("Estop"); return nil }
func (m *mockIO) EstopOff() error                  { m.setCall("EstopReset"); return nil }
func (m *mockIO) IoAbort(int32) error              { return nil }
func (m *mockIO) SetDebug(int32) error             { return nil }
func (m *mockIO) GetCmdStatus() (int32, error)     { return IOStatusDone, nil }
func (m *mockIO) GetToolInSpindle() (int32, error) { return 0, nil }
func (m *mockIO) GetPocketPrepped() (int32, error) { return 0, nil }
func (m *mockIO) GetToolStatus() (int32, int32, int32, error) {
	tis, _ := m.GetToolInSpindle()
	pp, _ := m.GetPocketPrepped()
	return tis, pp, 0, nil
}
func (m *mockIO) GetIOFullStatus() (IOFullStatus, error) {
	return IOFullStatus{Estop: false}, nil
}

// mockStatus implements MotionStatusReader for testing. It reports motion as
// enabled: SetState(ON) settles on a published Enabled=1 before committing, so
// a healthy mock must reflect the enable or every power-on would time out.
// Tests exercising a refused/lost enable use a mock with a settable flag
// (mockStatusWithError) and flip it AFTER power-on.
// mockStatus reports an enabled machine; linked to a mockMotion (mot) it
// also reports the motion mode that mock was last switched to.
type mockStatus struct {
	mot *mockMotion
	// axis.N.jog-enable as motion reports it back (jog wheel enables).
	wheelEnable atomic.Uint32
}

func (m *mockStatus) GetStatus() (motstat.MotionStatus, error) {
	st := motstat.MotionStatus{Enabled: 1}
	if m.mot != nil {
		m.mot.mu.Lock()
		st.Coord, st.Teleop = m.mot.coord, m.mot.teleop
		m.mot.mu.Unlock()
	}
	en := m.wheelEnable.Load()
	for i := range st.Axes {
		if en&(1<<i) != 0 {
			st.Axes[i].JogEnable = 1
		}
	}
	return st, nil
}
func (m *mockStatus) GetPosCmd() (motstat.Pose, error)      { return motstat.Pose{}, nil }
func (m *mockStatus) GetPosFb() (motstat.Pose, error)       { return motstat.Pose{}, nil }
func (m *mockStatus) GetInpos() (int32, error)              { return 1, nil }
func (m *mockStatus) GetExecId() (int32, error)             { return 0, nil }
func (m *mockStatus) GetQueueDepth() (int32, error)         { return 0, nil }
func (m *mockStatus) GetCommandNumEcho() (int32, error)     { return 0, nil }
func (m *mockStatus) GetCommandStatus() (int32, error)      { return 0, nil }
func (m *mockStatus) GetSynchDi(int32) (int32, error)       { return 0, nil }
func (m *mockStatus) GetAnalogInput(int32) (float64, error) { return 0, nil }

func newTestTask(t *testing.T) (*Task, *mockMotion, *mockIO) {
	t.Helper()
	mot := &mockMotion{}
	io := &mockIO{}
	stat := &mockStatus{mot: mot}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(mot, io, stat, logger)
	t.Cleanup(task.Shutdown)
	task.SetIOStatusReader(io)
	// Match production's default (config.go: [TRAJ]SPINDLES default 1) so the
	// task-layer spindle range check accepts spindle 0.
	task.numSpindles = 1
	return task, mot, io
}

// bringUp transitions the task from estop to ON.
func bringUp(t *testing.T, task *Task) {
	t.Helper()
	if err := task.SetState(int32(StateEstopReset)); err != nil {
		t.Fatalf("bringUp SetState(EstopReset): %v", err)
	}
	if err := task.SetState(int32(StateOn)); err != nil {
		t.Fatalf("bringUp SetState(On): %v", err)
	}
}

func TestSetState_PowerOn(t *testing.T) {
	task, mot, _ := newTestTask(t)

	// Can't go directly to ON from estop
	err := task.SetState(int32(StateOn))
	if err == nil {
		t.Fatal("expected error going from ESTOP to ON")
	}

	// estop → estop_reset → on
	if err := task.SetState(int32(StateEstopReset)); err != nil {
		t.Fatalf("estop_reset: %v", err)
	}
	if err := task.SetState(int32(StateOn)); err != nil {
		t.Fatalf("on: %v", err)
	}
	if mot.last() != "Enable" {
		t.Fatalf("expected Enable, got %s", mot.last())
	}
	if task.state != StateOn {
		t.Fatalf("expected StateOn, got %s", task.state)
	}
}

// SetMode is accepted in any machine state, including ESTOP/OFF, matching C++:
// EMC_TASK_SET_MODE is handled under the OFF/ESTOP/ESTOP_RESET case
// (emctaskmain.cc:825) and emcTaskSetMode itself has no on-state gate
// (emctask.cc:264). A UI mode selector must be honored before the machine is
// enabled so the reported mode tracks the selector; the motion-mode side
// effects are no-ops while motion is disabled.
func TestSetMode_AllowedInEstop(t *testing.T) {
	task, _, _ := newTestTask(t) // fresh task is in ESTOP

	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto) in estop: unexpected error %v", err)
	}
	if task.mode != ModeAuto {
		t.Fatalf("mode = %v, want ModeAuto", task.mode)
	}
}

func TestSetMode_AutoSetCoord(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)

	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("set_mode auto: %v", err)
	}
	if mot.last() != "SetCoord" {
		t.Fatalf("expected SetCoord, got %s", mot.last())
	}
	if task.mode != ModeAuto {
		t.Fatalf("expected ModeAuto, got %s", task.mode)
	}
}

// homedStatus reports the first `homed` joints as homed; used to drive
// allHomed() in SetMode's jog-mode selection.
type homedStatus struct {
	mockStatus
	homed int
}

func (h *homedStatus) GetStatus() (motstat.MotionStatus, error) {
	ms, _ := h.mockStatus.GetStatus() // healthy mock — see mockStatus
	for j := 0; j < h.homed && j < len(ms.Joints); j++ {
		ms.Joints[j].Homed = 1
	}
	return ms, nil
}

// SetMode(MANUAL) picks the motion jog mode by homing state, matching C++
// emcTaskSetMode(EMC_TASK_MODE_MANUAL) (emctask.cc:274): all joints homed ->
// TELEOP (world/axis jog), otherwise FREE (per-joint jog).
func TestSetMode_ManualJogMode(t *testing.T) {
	t.Run("unhomed->SetFree", func(t *testing.T) {
		task, mot, _ := newTestTask(t)
		task.numJoints = 3 // mockStatus reports all joints unhomed
		bringUp(t, task)
		if err := task.SetMode(int32(ModeAuto)); err != nil {
			t.Fatalf("SetMode(Auto): %v", err)
		}

		if err := task.SetMode(int32(ModeManual)); err != nil {
			t.Fatalf("SetMode(Manual): %v", err)
		}
		if mot.last() != "SetFree" {
			t.Fatalf("lastCall = %s, want SetFree", mot.last())
		}
	})

	t.Run("homed->SetTeleop", func(t *testing.T) {
		task, mot, _ := newTestTask(t)
		task.status = &homedStatus{mockStatus: mockStatus{mot: mot}, homed: 3}
		task.numJoints = 3
		bringUp(t, task)
		if err := task.SetMode(int32(ModeAuto)); err != nil {
			t.Fatalf("SetMode(Auto): %v", err)
		}

		if err := task.SetMode(int32(ModeManual)); err != nil {
			t.Fatalf("SetMode(Manual): %v", err)
		}
		if mot.last() != "SetTeleop" {
			t.Fatalf("lastCall = %s, want SetTeleop", mot.last())
		}
	})
}

func TestJog_RequiresOn(t *testing.T) {
	task, _, _ := newTestTask(t)

	err := task.Jog(JogContinuous, true, 0, 100, 0)
	if !errors.Is(err, ErrNotOn) {
		t.Fatalf("expected ErrNotOn, got %v", err)
	}
}

func TestJog_ManualMode(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)

	if err := task.Jog(JogContinuous, true, 0, 100, 0); err != nil {
		t.Fatalf("jog: %v", err)
	}
	if mot.last() != "JogCont" {
		t.Fatalf("expected JogCont, got %s", mot.last())
	}
}

func TestJog_MDIBusyRejects(t *testing.T) {
	task, _, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeMDI)); err != nil {
		t.Fatalf("SetMode(MDI): %v", err)
	}
	task.interpState = InterpReading

	err := task.Jog(JogContinuous, true, 0, 100, 0)
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy, got %v", err)
	}
}

// A jog while task is in MDI switches motion to teleop/free and leaves the
// task mode at MDI. The next MDI must put motion back into coordinated mode:
// ensureMode used to see "already MDI" and return, and every MDI line after
// the jog failed in motion with "need to be enabled, in coord mode".
func TestEnsureMode_MDIAfterJogReentersCoord(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeMDI)); err != nil {
		t.Fatalf("SetMode(MDI): %v", err)
	}
	if err := task.Jog(JogIncrement, false, 0, 10, 1); err != nil {
		t.Fatalf("Jog: %v", err)
	}
	if coord, teleop := mot.mode(); coord != 0 || teleop != 1 {
		t.Fatalf("after jog: coord=%d teleop=%d, want teleop", coord, teleop)
	}

	task.mu.Lock()
	err := task.ensureMode(ModeMDI)
	task.mu.Unlock()
	if err != nil {
		t.Fatalf("ensureMode(MDI): %v", err)
	}
	if coord, teleop := mot.mode(); coord != 1 || teleop != 0 {
		t.Fatalf("after ensureMode(MDI): coord=%d teleop=%d, want coord", coord, teleop)
	}
}

// refuseCoordMotion drops every SetCoord, as motion does while not in
// position (a jog still running out).
type refuseCoordMotion struct{ mockMotion }

func (m *refuseCoordMotion) SetCoord() error { m.setCall("SetCoord"); return nil }

// When motion does not enter coordinated mode, the MDI is refused with a
// reason instead of queueing lines motion will reject one by one.
func TestEnsureMode_MDIRefusedWhenMotionStaysOutOfCoord(t *testing.T) {

	mot := &refuseCoordMotion{}
	io := &mockIO{}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(mot, io, &mockStatus{mot: &mot.mockMotion}, logger)
	t.Cleanup(task.Shutdown)
	task.SetPollInterval(time.Millisecond)
	task.timing.coordSwitch.Store(int64(20 * time.Millisecond))
	task.SetIOStatusReader(io)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeMDI)); !errors.Is(err, errNotCoord) {
		t.Fatalf("SetMode(MDI) = %v, want errNotCoord", err)
	}

	task.mu.Lock()
	err := task.ensureMode(ModeMDI)
	task.mu.Unlock()
	if !errors.Is(err, errNotCoord) {
		t.Fatalf("ensureMode(MDI) = %v, want errNotCoord", err)
	}
	if n := mot.countCall("SetCoord"); n < 2 {
		t.Fatalf("SetCoord sent %d times, want it re-sent while waiting", n)
	}
}

// refuseCoordTask is a powered-up task whose motion never enters coordinated
// mode, with the coord wait shortened to timeout.
func refuseCoordTask(t *testing.T, timeout time.Duration) (*Task, *refuseCoordMotion) {
	t.Helper()

	mot := &refuseCoordMotion{}
	io := &mockIO{}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(mot, io, &mockStatus{mot: &mot.mockMotion}, logger)
	t.Cleanup(task.Shutdown)
	task.SetPollInterval(time.Millisecond)
	task.timing.coordSwitch.Store(int64(timeout))
	task.SetIOStatusReader(io)
	bringUp(t, task)
	return task, mot
}

func taskMode(task *Task) TaskMode {
	task.mu.Lock()
	defer task.mu.Unlock()
	return task.mode
}

// A refused switch leaves task in the mode it was in: stat, the halui mode
// pins and the jog rules must not claim MDI while motion is still in teleop.
func TestSetMode_MDIRefusedKeepsPreviousMode(t *testing.T) {
	task, _ := refuseCoordTask(t, 20*time.Millisecond)
	before := taskMode(task)
	if err := task.SetMode(int32(ModeMDI)); !errors.Is(err, errNotCoord) {
		t.Fatalf("SetMode(MDI) = %v, want errNotCoord", err)
	}
	if got := taskMode(task); got != before {
		t.Fatalf("task mode %s after the refused switch, want %s", got, before)
	}
}

// An abort must not queue behind the wait for coordinated mode (the wait
// holds cmdMu, which the abort takes next): it ends the wait at once.
func TestSetMode_AbortEndsCoordWait(t *testing.T) {
	// The wait must be the full timeout's worth away from ending on its own,
	// so only the abort can end it: errCoordAborted then says it did.
	task, mot := refuseCoordTask(t, time.Hour)
	sent := mot.countCall("SetCoord")
	done := make(chan struct{})
	go func() {
		defer close(done)
		// enterCoord sends SetCoord once after reading abortSeq; the wait loop
		// re-sends it. A re-send is the wait running past that read, so an
		// abort from here on is one the wait must see -- not a sleep that
		// hopes SetMode has got that far.
		for mot.countCall("SetCoord") < sent+2 {
			time.Sleep(time.Millisecond)
		}
		task.signalAbort()
	}()
	err := task.SetMode(int32(ModeMDI))
	<-done
	if !errors.Is(err, errCoordAborted) {
		t.Fatalf("SetMode(MDI) = %v, want errCoordAborted", err)
	}
}

// droppingStatus is a mockStatus whose Enabled flag can be cleared (an ESTOP
// while a command waits on motion).
type droppingStatus struct {
	mockStatus
	enabled atomic.Int32
}

func (s *droppingStatus) GetStatus() (motstat.MotionStatus, error) {
	ms, err := s.mockStatus.GetStatus()
	ms.Enabled = s.enabled.Load()
	return ms, err
}

// Motion going off during the wait (an ESTOP) ends it as well: nothing moves
// to wait for, and the mode is accepted as it is while the machine is off.
func TestSetMode_EstopEndsCoordWait(t *testing.T) {

	mot := &refuseCoordMotion{}
	io := &mockIO{}
	st := &droppingStatus{mockStatus: mockStatus{mot: &mot.mockMotion}}
	st.enabled.Store(1)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	task := NewTask(mot, io, st, logger)
	t.Cleanup(task.Shutdown)
	task.SetPollInterval(time.Millisecond)
	// The wait must be the full timeout's worth away from ending on its own,
	// so only motion going off can end it.
	task.timing.coordSwitch.Store(int64(time.Hour))
	task.SetIOStatusReader(io)
	bringUp(t, task)

	sent := mot.countCall("SetCoord")
	done := make(chan struct{})
	go func() {
		defer close(done)
		// A re-sent SetCoord is the wait loop running: motion goes off while
		// the wait is in progress, not before it started.
		for mot.countCall("SetCoord") < sent+2 {
			time.Sleep(time.Millisecond)
		}
		st.enabled.Store(0)
	}()
	err := task.SetMode(int32(ModeMDI))
	<-done
	if err != nil {
		t.Fatalf("SetMode(MDI) with motion going off = %v, want nil", err)
	}
	if got := taskMode(task); got != ModeMDI {
		t.Fatalf("task mode %s, want MDI (accepted while the machine is off)", got)
	}
}

// TestAutoCommand_EnsureModeWhenIdle pins an INTENTIONAL divergence from C++
// milltask. In an idle Manual mode, a RUN command auto-switches the machine to
// AUTO (ensureMode) and proceeds; C++ instead rejects it ("Can't do that in
// manual mode", emctaskmain.cc:1003-1007). This is the deliberate stratuMAK
// "auto change mode" model: a mode selector on the command, not a precondition.
// Verified: with no program loaded the error is ErrNoProgram (the mode switch
// happened and the run path ran), NOT ErrWrongMode (rejected in manual).
func TestAutoCommand_EnsureModeWhenIdle(t *testing.T) {
	task, _, _ := newTestTask(t)
	bringUp(t, task)

	err := task.AutoCommand(AutoRun, 0)
	if !errors.Is(err, ErrNoProgram) {
		t.Fatalf("expected ErrNoProgram (mode auto-switched), got %v", err)
	}
}

func TestEnsureMode_RejectsWhenBusy(t *testing.T) {
	task, _, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto): %v", err)
	}

	// Simulate interpreter busy.
	task.mu.Lock()
	task.interpState = InterpReading
	task.mu.Unlock()

	// MDI requires MDI mode; ensureMode should fail because interp is busy.
	err := task.MDI("G0 X0")
	if !errors.Is(err, ErrBusy) {
		t.Fatalf("expected ErrBusy when interp active, got %v", err)
	}
}

func TestAutoCommand_RunRequiresProgram(t *testing.T) {
	task, _, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto): %v", err)
	}

	err := task.AutoCommand(AutoRun, 0)
	if !errors.Is(err, ErrNoProgram) {
		t.Fatalf("expected ErrNoProgram, got %v", err)
	}
}

func TestAutoCommand_PauseCallsMotion(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto): %v", err)
	}
	// Simulate an actively running program so pause is meaningful (C10 gates
	// pause on the interpreter actually reading).
	task.mu.Lock()
	task.interpState = InterpReading
	task.mu.Unlock()

	if err := task.AutoCommand(AutoPause, 0); err != nil {
		t.Fatalf("auto pause: %v", err)
	}
	if mot.last() != "Pause" {
		t.Fatalf("expected Pause, got %s", mot.last())
	}
}

// TestAutoCommand_PauseWhileIdleIsNoop is the C10 regression: pausing in AUTO
// with no program running must NOT set InterpPaused (nothing would ever lift it,
// wedging programBusy() until Abort/E-stop) and must not call motion.Pause.
func TestAutoCommand_PauseWhileIdleIsNoop(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto): %v", err)
	}

	if err := task.AutoCommand(AutoPause, 0); err != nil {
		t.Fatalf("auto pause: %v", err)
	}
	if mot.last() == "Pause" {
		t.Fatalf("pause while idle must not call motion.Pause")
	}
	task.mu.Lock()
	st := task.interpState
	task.mu.Unlock()
	if st == InterpPaused {
		t.Fatalf("pause while idle wedged interpState at Paused (C10)")
	}

	// A subsequent MDI/run must still be accepted (not wedged).
	if busy := func() bool { task.mu.Lock(); defer task.mu.Unlock(); return task.programBusy() }(); busy {
		t.Fatalf("programBusy() true after idle pause — task wedged")
	}
}

func TestFlood_On(t *testing.T) {
	task, _, io := newTestTask(t)
	bringUp(t, task)

	if err := task.Flood(true); err != nil {
		t.Fatalf("flood on: %v", err)
	}
	if io.last() != "FloodOn" {
		t.Fatalf("expected FloodOn, got %s", io.last())
	}
}

func TestAbort_AlwaysSucceeds(t *testing.T) {
	task, mot, _ := newTestTask(t)

	if err := task.Abort(); err != nil {
		t.Fatalf("abort: %v", err)
	}
	// Abort stops motion (it also stops the configured spindle afterwards, so
	// Abort is no longer necessarily the *last* motion call).
	if !mot.hasCall("Abort") {
		t.Fatalf("expected motion Abort to be called, calls=%v", mot.calls)
	}
	if task.interpState != InterpIdle {
		t.Fatalf("expected InterpIdle after abort")
	}
}

func TestSpindle_Forward(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)

	if err := task.Spindle(SpindleForward, 1000, 0, 0); err != nil {
		t.Fatalf("spindle fwd: %v", err)
	}
	if mot.last() != "SpindleOn" {
		t.Fatalf("expected SpindleOn, got %s", mot.last())
	}
}

// TestSpindle_BroadcastAndRange covers C12: spindle_num -1 is the all-spindles
// broadcast (accepted end-to-end), and an index past the configured spindle
// count is rejected by the authoritative task-layer check.
func TestSpindle_BroadcastAndRange(t *testing.T) {
	task, mot, _ := newTestTask(t) // numSpindles = 1
	bringUp(t, task)

	if err := task.Spindle(SpindleForward, 1000, -1, 0); err != nil {
		t.Fatalf("broadcast spindle (-1) rejected: %v", err)
	}
	if !mot.hasCall("SpindleOn") {
		t.Fatalf("expected SpindleOn for broadcast, calls=%v", mot.calls)
	}
	if err := task.SetSpindleOverride(1.0, -1); err != nil {
		t.Fatalf("broadcast override (-1) rejected: %v", err)
	}
	// Index past the configured count (numSpindles=1) is rejected.
	if err := task.Spindle(SpindleForward, 1000, 5, 0); err == nil {
		t.Fatalf("expected spindle 5 rejected with numSpindles=1")
	}
	if err := task.SetSpindleOverride(1.0, 5); err == nil {
		t.Fatalf("expected override spindle 5 rejected with numSpindles=1")
	}
}

func TestProgramOpen_AnyModeAnyState(t *testing.T) {
	// program_open resolves the filename against the program directories
	// before the interpreter sees it, so the test needs a resolver and real
	// files (see internal/pathres).
	dir := t.TempDir()
	pathres.SetDefaultForTest(t, dir)
	for _, name := range []string{"test.ngc", "test2.ngc"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("M2\n"), 0o644); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	task, _, _ := newTestTask(t)
	bringUp(t, task)

	// Works in MANUAL mode (no mode guard)
	if err := task.ProgramOpen("test.ngc"); err != nil {
		t.Fatalf("program_open in MANUAL: %v", err)
	}
	if !task.programOpen {
		t.Fatal("expected programOpen=true")
	}

	// Also works in AUTO
	if err := task.SetMode(int32(ModeAuto)); err != nil {
		t.Fatalf("SetMode(Auto): %v", err)
	}
	if err := task.ProgramOpen("test2.ngc"); err != nil {
		t.Fatalf("program_open in AUTO: %v", err)
	}
}

// estopOrderIO notes the task state at the estop request.
type estopOrderIO struct {
	*mockIO
	task    *Task
	stateAt TaskState
	calls   int
}

func (e *estopOrderIO) EstopOn() error {
	e.task.mu.Lock()
	e.stateAt = e.task.state
	e.task.mu.Unlock()
	e.calls++
	return e.mockIO.EstopOn()
}

// TestSetState_EstopRequestBeforeState: a commanded estop drops
// user-enable-out before the state says Estop. The estop state follows
// emc-enable-in: Estop with the request still high reads as an estop already
// cleared (monitor.checkEstop turns it into estop-reset), and the late request
// then knocked a following estop reset back into estop.
func TestSetState_EstopRequestBeforeState(t *testing.T) {
	task, _, io := newTestTask(t)
	bringUp(t, task)
	eio := &estopOrderIO{mockIO: io, task: task}
	task.io = eio

	if err := task.SetState(int32(StateEstop)); err != nil {
		t.Fatalf("SetState(Estop): %v", err)
	}
	if eio.calls != 1 {
		t.Fatalf("EstopOn called %d times, want once", eio.calls)
	}
	if eio.stateAt != StateOn {
		t.Errorf("the estop request went out with the state already %s, want it before the state changed (On)", eio.stateAt)
	}
}

// The loaded program survives an estop (and the machine-off that shares its
// teardown): 2.9 closes the interpreter's file handle on abort but keeps
// emcStatus->task.file, and re-opens it on the next run. Clearing it here left
// every UI without a title, without a run gate, and without a way back but
// re-opening the file by hand.
func TestSetState_EstopKeepsLoadedProgram(t *testing.T) {
	dir := t.TempDir()
	pathres.SetDefaultForTest(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "keep.ngc"), []byte("M2\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	task, _, _ := newTestTask(t)
	bringUp(t, task)
	if err := task.ProgramOpen("keep.ngc"); err != nil {
		t.Fatalf("ProgramOpen: %v", err)
	}
	want := task.programFile

	if err := task.SetState(int32(StateEstop)); err != nil {
		t.Fatalf("SetState(Estop): %v", err)
	}
	if task.programFile != want || !task.programOpen {
		t.Fatalf("estop dropped the program: file=%q open=%v (want %q, true)",
			task.programFile, task.programOpen, want)
	}
	// And it is still runnable after the machine comes back — requireProgram
	// is the gate that reported "No program loaded".
	bringUp(t, task)
	if err := task.requireProgram(); err != nil {
		t.Fatalf("requireProgram after estop cycle: %v", err)
	}

	// Machine off is the other half of the same teardown.
	if err := task.SetState(int32(StateOff)); err != nil {
		t.Fatalf("SetState(Off): %v", err)
	}
	if task.programFile != want || !task.programOpen {
		t.Fatalf("machine-off dropped the program: file=%q open=%v",
			task.programFile, task.programOpen)
	}
}

// bootID identifies one run of the task: a client uses it to tell "the task I
// am talking to restarted" from "nothing changed", which no other stat field
// can express (they all restart at zero and can collide with what the client
// last saw).
func TestBootID_DistinctPerTaskAndReportedInStat(t *testing.T) {
	task, _, _ := newTestTask(t)
	if task.bootID == 0 {
		t.Fatal("bootID not set")
	}
	if got := task.BuildStat().BootId; got != task.bootID {
		t.Fatalf("stat.BootId = %d, want %d", got, task.bootID)
	}
	other, _, _ := newTestTask(t)
	if other.bootID == task.bootID {
		t.Fatal("two tasks report the same bootID — a restart would be invisible")
	}
}

func TestHome_RequiresOn(t *testing.T) {
	task, _, _ := newTestTask(t)

	err := task.Home(0)
	if !errors.Is(err, ErrNotOn) {
		t.Fatalf("expected ErrNotOn, got %v", err)
	}
}

func TestHome_CallsMotion(t *testing.T) {
	task, mot, _ := newTestTask(t)
	bringUp(t, task)

	if err := task.Home(0); err != nil {
		t.Fatalf("home: %v", err)
	}
	if mot.last() != "JointHome" {
		t.Fatalf("expected JointHome, got %s", mot.last())
	}
}
