// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/canon"
	"github.com/stratuMAK/stratumak/src/stmak/generated/gmi/tooltable"
	"github.com/stratuMAK/stratumak/src/stmak/internal/motsetup"
	"github.com/stratuMAK/stratumak/src/stmak/internal/pathres"
)

// Canon unit systems.
const (
	CanonUnitsInches = 1
	CanonUnitsMM     = 2
	CanonUnitsCM     = 3
)

// Canon plane selection.
const (
	CanonPlaneXY = 1
	CanonPlaneYZ = 2
	CanonPlaneXZ = 3
	CanonPlaneUV = 4
	CanonPlaneVW = 5
	CanonPlaneWU = 6
)

// Canon motion modes.
const (
	CanonExactStop  = 1
	CanonExactPath  = 2
	CanonContinuous = 3
)

// TP termination conditions — the single tc_types.h mirror lives in
// internal/motsetup, shared with pnptask.
const (
	tpTermCondStop      = motsetup.TPTermCondStop
	tpTermCondExact     = motsetup.TPTermCondExact
	tpTermCondParabolic = motsetup.TPTermCondParabolic

	// defaultBlendTolMM is the default blending tolerance the C canon's
	// INIT_CANON asserts at every Interp::init: 0.001 inch on an inch machine,
	// 0.001*25.4 mm on a mm machine — 0.0254 mm either way (emccanon.cc).
	defaultBlendTolMM = 0.0254
)

// canonModeToTPTermCond maps interpreter canon motion modes to TP term conditions.
func canonModeToTPTermCond(mode int32) int32 {
	switch mode {
	case CanonContinuous:
		return tpTermCondParabolic
	case CanonExactPath:
		return tpTermCondExact
	default:
		return tpTermCondStop
	}
}

// Canon feed reference.
const (
	CanonWorkpiece = 1
	CanonXYZ       = 2
)

// CanonState holds the interpreter-side state that tracks coordinate
// systems, units, feed rates, and other modal state needed to convert
// G-code interpreter callbacks into motctl commands.
type CanonState struct {
	// Coordinate offsets (stored in mm, absolute)
	g5xOffset  Pose
	g5xIndex   int32 // active G5x system (1=G54, 2=G55, ...)
	g92Offset  Pose
	xyRotation float64

	// Current endpoint (absolute, mm)
	endPoint Pose

	// Units and plane
	lengthUnits int32 // CanonUnitsInches/MM/CM
	activePlane int32

	// Tool offset (mm)
	toolOffset Pose

	// Motion parameters
	motionMode      int32   // CanonExact/Continuous/ExactPath
	motionTolerance float64 // blending tolerance (mm)
	naivecamTol     float64 // naive CAM tolerance (mm)
	feedMode        int32   // 0 = units/min (G93/G94), 1 = units/rev (G95) — as delivered by SET_FEED_MODE
	synched         bool    // spindle sync active (2.9 canon.spindle[n].synched); set/cleared by Start/StopSpeedFeedSynch
	feedPerRev      float64 // last G95 F word (prog units/rev) — re-issued by the traverse sync brackets

	// Feed rates (internal, mm/sec or deg/sec)
	linearFeedRate  float64
	angularFeedRate float64
	traverseRate    float64

	// Spindle
	spindleNum    int32      // current spindle for synch motion
	spindleSpeed  [8]float64 // commanded speed: RPM, or surface speed in CSS mode
	spindleDir    [8]int32   // 0=off, 1=CW, -1=CCW
	spindleCssMax [8]float64 // G96 constant-surface-speed cap (RPM); 0 = RPM mode
	spindleWait   [8]int32   // last wait-for-at-speed flag (reused by S retune)

	// Flags
	feedOverrideEnabled  bool
	speedOverrideEnabled [8]bool
	feedHoldEnabled      bool
	adaptiveFeedEnabled  bool
	optionalProgramStop  bool
	blockDelete          bool
	floodOn              bool
	mistOn               bool

	// Floating-tap cycle (G84/G74), between START_ and STOP_TAPPING_CYCLE.
	// Motion suspends the overrides itself for the cycle's segments, so the
	// override calls the cycle makes inside it only update the flags above.
	// tapSaved* are the flags as the cycle found them: if the interpreter is
	// reset with the read-ahead inside a cycle, the cycle's closing calls
	// never come, and OnReset puts the flags back from these.
	tapping       bool
	tapSavedFeed  bool
	tapSavedSpeed [8]bool

	// Rotary unlock: joint number to unlock for traverse (-1 = none)
	rotaryUnlockForTraverse int32

	// Latest packed interp state tag (UPDATE_TAG canon call, one per
	// executed block). Attached to queued motion segments so an abort can
	// restore the executing segment's modal state (restore_from_tag).
	currentTag []byte
}

// NewCanonState returns a CanonState with sensible defaults.
func NewCanonState() *CanonState {
	cs := &CanonState{
		lengthUnits:             CanonUnitsMM,
		activePlane:             CanonPlaneXY,
		g5xIndex:                1, // G54 default (same as C canon)
		motionMode:              CanonContinuous,
		motionTolerance:         0.0254, // 0.001 inch default (same as C canon)
		linearFeedRate:          0,      // set by SET_FEED_RATE or synch
		traverseRate:            0,      // set from INI
		feedOverrideEnabled:     true,
		feedHoldEnabled:         true,
		rotaryUnlockForTraverse: -1,
	}
	for i := range cs.speedOverrideEnabled {
		cs.speedOverrideEnabled[i] = true
	}
	return cs
}

// unitScale returns the conversion factor from program units to mm.
func (cs *CanonState) unitScale() float64 {
	switch cs.lengthUnits {
	case CanonUnitsInches:
		return 25.4
	case CanonUnitsCM:
		return 10.0
	default:
		return 1.0
	}
}

// fromProg converts a program-unit length to internal mm.
func (cs *CanonState) fromProg(v float64) float64 {
	return v * cs.unitScale()
}

// toProg converts internal mm to program units.
func (cs *CanonState) toProg(v float64) float64 {
	return v / cs.unitScale()
}

// rotate applies the XY rotation to x,y coordinates.
func rotate(x, y, angle float64) (float64, float64) {
	if angle == 0 {
		return x, y
	}
	sin, cos := math.Sincos(angle * math.Pi / 180.0)
	return x*cos - y*sin, x*sin + y*cos
}

// toAbsolute converts program coordinates to absolute machine coordinates (mm),
// applying offsets in the same order as the C canon: G92 → rotate → G5x → tool.
func (cs *CanonState) toAbsolute(x, y, z, a, b, c, u, v, w float64) Pose {
	// Convert from program units to mm
	xm := cs.fromProg(x)
	ym := cs.fromProg(y)
	zm := cs.fromProg(z)
	um := cs.fromProg(u)
	vm := cs.fromProg(v)
	wm := cs.fromProg(w)

	// Step 1: add G92 offset
	xm += cs.g92Offset.X
	ym += cs.g92Offset.Y
	zm += cs.g92Offset.Z
	um += cs.g92Offset.U
	vm += cs.g92Offset.V
	wm += cs.g92Offset.W

	// Step 2: apply XY rotation
	xm, ym = rotate(xm, ym, cs.xyRotation)

	// Step 3: add G5x offset
	xm += cs.g5xOffset.X
	ym += cs.g5xOffset.Y
	zm += cs.g5xOffset.Z
	um += cs.g5xOffset.U
	vm += cs.g5xOffset.V
	wm += cs.g5xOffset.W

	// Step 4: add tool offset
	xm += cs.toolOffset.X
	ym += cs.toolOffset.Y
	zm += cs.toolOffset.Z
	um += cs.toolOffset.U
	vm += cs.toolOffset.V
	wm += cs.toolOffset.W

	return Pose{
		X: xm, Y: ym, Z: zm,
		A: a + cs.g92Offset.A + cs.g5xOffset.A + cs.toolOffset.A,
		B: b + cs.g92Offset.B + cs.g5xOffset.B + cs.toolOffset.B,
		C: c + cs.g92Offset.C + cs.g5xOffset.C + cs.toolOffset.C,
		U: um, V: vm, W: wm,
	}
}

// toAbsoluteXYZ converts XYZ program coordinates to absolute machine
// coordinates, applying the same offset chain as toAbsolute but only for XYZ.
// Used for arc center computation.
func (cs *CanonState) toAbsoluteXYZ(x, y, z float64) Cartesian {
	xm := cs.fromProg(x) + cs.g92Offset.X
	ym := cs.fromProg(y) + cs.g92Offset.Y
	zm := cs.fromProg(z) + cs.g92Offset.Z
	xm, ym = rotate(xm, ym, cs.xyRotation)
	xm += cs.g5xOffset.X + cs.toolOffset.X
	ym += cs.g5xOffset.Y + cs.toolOffset.Y
	zm += cs.g5xOffset.Z + cs.toolOffset.Z
	return Cartesian{X: xm, Y: ym, Z: zm}
}

// fromAbsolute converts absolute machine coordinates back to program coordinates,
// inverting toAbsolute: subtract tool → subtract G5x → unrotate → subtract G92 → toProg.
func (cs *CanonState) fromAbsolute(p Pose) Pose {
	// Step 1: subtract tool offset
	x := p.X - cs.toolOffset.X
	y := p.Y - cs.toolOffset.Y
	z := p.Z - cs.toolOffset.Z
	u := p.U - cs.toolOffset.U
	v := p.V - cs.toolOffset.V
	w := p.W - cs.toolOffset.W
	a := p.A - cs.toolOffset.A - cs.g5xOffset.A - cs.g92Offset.A
	b := p.B - cs.toolOffset.B - cs.g5xOffset.B - cs.g92Offset.B
	c := p.C - cs.toolOffset.C - cs.g5xOffset.C - cs.g92Offset.C

	// Step 2: subtract G5x offset
	x -= cs.g5xOffset.X
	y -= cs.g5xOffset.Y
	z -= cs.g5xOffset.Z
	u -= cs.g5xOffset.U
	v -= cs.g5xOffset.V
	w -= cs.g5xOffset.W

	// Step 3: unrotate (negate the angle)
	x, y = rotate(x, y, -cs.xyRotation)

	// Step 4: subtract G92 offset
	x -= cs.g92Offset.X
	y -= cs.g92Offset.Y
	z -= cs.g92Offset.Z
	u -= cs.g92Offset.U
	v -= cs.g92Offset.V
	w -= cs.g92Offset.W

	// Step 5: convert to program units
	return Pose{
		X: cs.toProg(x), Y: cs.toProg(y), Z: cs.toProg(z),
		A: a, B: b, C: c,
		U: cs.toProg(u), V: cs.toProg(v), W: cs.toProg(w),
	}
}

// Canon is the set of canon callback implementations that push QueuedCmds
// to the Task's sequencer queue. It holds the CanonState and a reference
// to the owning Task.
type Canon struct {
	state             *CanonState
	task              *Task
	parameterFileName string
	discard           bool // when true, enqueue is a no-op (used during seek)
	nextSerial        int32
	// Last interpreter file name seen by allocSerial and its absolutised
	// form. The interpreter stays in one file for long runs of segments, so
	// caching the pair keeps the normalisation off the per-segment path.
	// Producer-owned like nextSerial — interp execution is never concurrent.
	fileRaw string
	fileAbs string
	// enqueueCount counts every command enqueued to the sequencer (not just
	// motion, unlike nextSerial). finishMDI compares it across an o-word
	// continuation Execute to tell whether anything needs draining (E5). Plain
	// int — interp execution is never concurrent (cmdMu / producer-owned).
	enqueueCount int64
	// lastTerm* caches the last SET_TERM_COND emitted by SetMotionControlMode so
	// it re-emits only when the blending mode/tolerance changes — matching the C
	// canon (SET_MOTION_CONTROL_MODE), emitted at the G61/G64 parse rather than
	// before every feed move. On the Canon (not CanonState) so it persists across
	// program boundaries like the C canon's cached value.
	lastTermCond int32
	lastTermTol  float64
	lastTermSet  bool
	// chained is the naive-CAM straight-feed buffer (2.9 chained_points);
	// see canon_naivecam.go. Producer-goroutine-owned like all canon state.
	chained []chainedPt
	// pendingTools makes tool-table writes visible to the interpreter's own
	// reads before the queued store write has executed — see
	// canon_tooltable_pending.go for why that is required.
	pendingToolsMu sync.Mutex
	pendingTools   map[int32]tooltable.ToolEntry
}

// Compile-time check that Canon implements the generated CanonCallbacks interface.
var _ canon.CanonCallbacks = (*Canon)(nil)

// machineCanonUnits maps the machine's [TRAJ]LINEAR_UNITS (machine-units-per-mm)
// to the canonical G20/G21 startup mode, mirroring the C canon's INIT_CANON: an
// inch machine starts the interpreter in G20, a mm machine in G21 (the interp
// reads GetExternalLengthUnitType at init/synch). Unknown/unset units default to
// mm, like INIT_CANON's "non-standard length units" fallback (and like the
// pre-config state — loadTraj refreshes this once LINEAR_UNITS is parsed).
func machineCanonUnits(linearUnits float64) int32 {
	if math.Abs(linearUnits-1.0/25.4) < 1e-3 {
		return CanonUnitsInches
	}
	return CanonUnitsMM
}

// NewCanon creates a Canon instance tied to a Task.
func NewCanon(t *Task) *Canon {
	cs := NewCanonState()
	cs.lengthUnits = machineCanonUnits(t.linearUnits)
	return &Canon{
		state: cs,
		task:  t,
	}
}

// setDiscard enables/disables discard mode for run-from-line seeking.
// When discard is true, enqueue drops commands instead of queueing them.
func (c *Canon) setDiscard(d bool) {
	c.discard = d
}

// allocSerial returns the next segment serial id and registers the G-code
// location in the task's side table. Serials start at 1; 0 is reserved as
// the "nothing executing" sentinel used by UI code.
// serial returns the next motion-segment id the canon will allocate. Callers in
// the runProgram goroutine use it to bracket the ids queued during one interp
// execute, so those segments can be tagged with that line's active codes.
func (c *Canon) serial() int32 { return c.nextSerial }

func (c *Canon) allocSerial(lineno int32) int32 {
	return c.allocSerialAt(lineno, c.currentFileName())
}

// allocSerialAt registers the segment against an explicitly supplied source
// file instead of asking the interpreter for it now. Deferred emitters (the
// naive-CAM chain) must use this: they flush while a LATER line is executing,
// and if an o-word call has since switched files, asking now files the
// segment under a program whose line numbering has nothing to do with lineno.
func (c *Canon) allocSerialAt(lineno int32, file string) int32 {
	if c.nextSerial == 0 {
		c.nextSerial = 1
	}
	id := c.nextSerial
	c.nextSerial++
	c.task.registerMotion(id, file, lineno)
	return id
}

// currentFileName returns the file the interpreter is reading, as an absolute
// path. It is asked per segment rather than per line because an o-word call
// switches files in the middle of an Execute (an MDI `o<sub> call` runs the
// whole sub inside one call), so a per-line snapshot would mis-attribute
// everything the sub emits.
//
// find_ngc_file's first branch opens a cwd-relative name as-is, so the raw
// answer can be relative. Clients resolve motion_file against the server to
// fetch its text, and this process's cwd is the base the interpreter used —
// absolutise here, where that is still true.
func (c *Canon) currentFileName() string {
	if c.task.interp == nil {
		return ""
	}
	raw := c.task.interp.FileName()
	if raw == c.fileRaw {
		return c.fileAbs
	}
	abs := pathres.Canonical(raw)
	c.fileRaw, c.fileAbs = raw, abs
	return abs
}

// --- State-setting callbacks (modify canon state, no queued commands) ---

func (c *Canon) InitCanon() {
	// Preserve coordinate offsets across reset — these are persistent
	// interpreter-managed state (set during interp.init from the var file
	// and by explicit G10/G54-G59 commands). The C canon's INIT_CANON
	// zeros them too, but in the C milltask interp.init() is always
	// called at startup to restore them. For the Go milltask, opening a
	// file triggers reset→InitCanon without a subsequent init(), so we
	// must preserve them here to avoid losing work offsets.
	saved := struct {
		g5xOffset  Pose
		g5xIndex   int32
		g92Offset  Pose
		xyRotation float64
		toolOffset Pose
	}{
		g5xOffset:  c.state.g5xOffset,
		g5xIndex:   c.state.g5xIndex,
		g92Offset:  c.state.g92Offset,
		xyRotation: c.state.xyRotation,
		toolOffset: c.state.toolOffset,
	}
	// Queued-but-unexecuted tool-table writes are abandoned with the rest of
	// the previous run's queue (canon_tooltable_pending.go).
	c.clearPendingTools()
	*c.state = *NewCanonState()
	// Modal length units restart in the machine's native units (G20 on an inch
	// machine, G21 on mm), like the C canon's INIT_CANON.
	c.state.lengthUnits = machineCanonUnits(c.task.linearUnits)
	c.state.g5xOffset = saved.g5xOffset
	c.state.g5xIndex = saved.g5xIndex
	c.state.g92Offset = saved.g92Offset
	c.state.xyRotation = saved.xyRotation
	c.state.toolOffset = saved.toolOffset

	// Mirror the C canon INIT_CANON tail: re-assert the default blending mode
	// to the TP on every interpreter init. The TP's term cond survives program
	// end AND abort (tpClear preserves it; only tpInit resets it), so without
	// this a G61 / G64 P<tol> would leak from one program into the next, where
	// 2.9 guarantees a fresh SET_TERM_COND(BLEND, 0.0254mm). Routed through
	// SetMotionControlMode so it coalesces when the TP already has the default
	// (2.9 re-emits redundantly; motion-identical). The two init contexts this
	// emission cannot reach the TP from are covered by pushDefaultTermCond:
	// boot (no queue yet — skipped here via sequencerUp, module Start pushes)
	// and teardown resets (enqueue into the aborted queue is silently dropped;
	// restartSequencer pushes right after).
	if c.task.sequencerUp() {
		c.resetTermCondDefault()
	}
}

// resetTermCondDefault re-asserts the default blending mode (G64 continuous,
// 0.0254 mm tolerance) like the C canon's INIT_CANON tail. The tolerance is
// passed in program units because SetMotionControlMode converts via fromProg.
func (c *Canon) resetTermCondDefault() {
	c.SetMotionControlMode(CanonContinuous, c.state.toProg(defaultBlendTolMM))
}

func (c *Canon) SetG5xOffset(origin int32, x, y, z, a, b, _c, u, v, w float64) {
	c.flushSegments()
	s := c.state
	s.g5xIndex = origin
	s.g5xOffset = Pose{
		X: s.fromProg(x), Y: s.fromProg(y), Z: s.fromProg(z),
		A: a, B: b, C: _c,
		U: s.fromProg(u), V: s.fromProg(v), W: s.fromProg(w),
	}
	c.task.previewSeq.Add(1)
}

func (c *Canon) SetG92Offset(x, y, z, a, b, _c, u, v, w float64) {
	c.flushSegments()
	s := c.state
	s.g92Offset = Pose{
		X: s.fromProg(x), Y: s.fromProg(y), Z: s.fromProg(z),
		A: a, B: b, C: _c,
		U: s.fromProg(u), V: s.fromProg(v), W: s.fromProg(w),
	}
	c.task.previewSeq.Add(1)
}

func (c *Canon) SetXyRotation(t float64) {
	c.state.xyRotation = t
	c.task.previewSeq.Add(1)
}

func (c *Canon) UseLengthUnits(units int32) {
	c.state.lengthUnits = units
}

func (c *Canon) SelectPlane(plane int32) {
	c.state.activePlane = plane
}

func (c *Canon) SetTraverseRate(rate float64) {
	c.state.traverseRate = rate
}

func (c *Canon) SetFeedRate(rate float64) {
	s := c.state
	if s.feedMode != 0 {
		// G95 units-per-rev: every F word (re)starts velocity-mode spindle
		// sync (2.9 SET_FEED_RATE) — the rate is per revolution, no /60. The
		// stored linear rate is only the vel cap for synched feeds (2.9 keeps
		// the raw prog value; here it is unit-scaled to mm like all rates).
		c.StartSpeedFeedSynch(s.spindleNum, rate, 1)
		s.feedPerRev = rate
		s.linearFeedRate = s.fromProg(rate)
		return
	}
	// units/min → units/sec. Linear feed is in program length units (scaled to
	// mm); angular feed is in degrees (never unit-scaled), matching C++
	// FROM_PROG_LEN / FROM_PROG_ANG. Both are set so the per-move blend can
	// pick the right one for pure-angular vs cartesian moves.
	newLinear := s.fromProg(rate) / 60.0
	newAngular := rate / 60.0
	// A feed change breaks the naive-CAM chain (2.9 SET_FEED_RATE flushes only
	// when the rate actually changes, so repeated F words don't split chains).
	if newLinear != s.linearFeedRate || newAngular != s.angularFeedRate {
		c.flushSegments()
	}
	s.linearFeedRate = newLinear
	s.angularFeedRate = newAngular
}

func (c *Canon) SetFeedReference(reference int32) {
	// Stored but rarely used in modern configs
}

func (c *Canon) SetFeedMode(spindle, mode int32) {
	c.flushSegments()
	c.state.feedMode = mode
	c.state.spindleNum = spindle
	// Leaving per-rev mode stops the spindle sync (2.9 SET_FEED_MODE) — this
	// is also the source of the trailing SET_SPINDLESYNC at M2/M30, which
	// resets the feed mode.
	if mode == 0 {
		c.StopSpeedFeedSynch()
	}
}

func (c *Canon) SetMotionControlMode(mode int32, tolerance float64) {
	c.flushSegments()
	s := c.state
	s.motionMode = mode
	s.motionTolerance = s.fromProg(tolerance)
	// Emit SET_TERM_COND here, where the blending mode/tolerance is set (G61/
	// G64), only on change — matching the C canon (SET_MOTION_CONTROL_MODE),
	// rather than re-emitting it before every feed move. Cached on the Canon so
	// it persists across programs (a later program that re-asserts the same G64
	// does not re-emit). SetMotionParamsCmd with Acc=0 sets only the term cond.
	term := canonModeToTPTermCond(mode)
	if !c.lastTermSet || term != c.lastTermCond || s.motionTolerance != c.lastTermTol {
		// Cache only what the sequencer actually accepted: a discarded or
		// dropped emission (run-from-line seek, an ON_ABORT_COMMAND running
		// under abortInterp, a teardown-closed queue) must not mark the term
		// cond as delivered — that would coalesce away the next real G61/G64
		// and leave the TP on a stale blending mode.
		if c.enqueue(&SetMotionParamsCmd{TermCond: term, Tolerance: s.motionTolerance}) {
			c.lastTermCond = term
			c.lastTermTol = s.motionTolerance
			c.lastTermSet = true
		}
	}
}

func (c *Canon) SetNaivecamTolerance(tolerance float64) {
	c.state.naivecamTol = c.state.fromProg(tolerance)
}

func (c *Canon) SetCutterRadiusCompensation(radius float64) {
	// Cutter comp is handled by the interpreter, not the canon layer
}

func (c *Canon) StartCutterRadiusCompensation(direction int32) {}
func (c *Canon) StopCutterRadiusCompensation()                 {}

func (c *Canon) UpdateEndPoint(x, y, z, a, b, _c, u, v, w float64) {
	// C canon only does FROM_PROG_LEN here (no offsets applied).
	// This is called by the interpreter to sync position without offset transform.
	s := c.state
	s.endPoint = Pose{
		X: s.fromProg(x), Y: s.fromProg(y), Z: s.fromProg(z),
		A: a, B: b, C: _c,
		U: s.fromProg(u), V: s.fromProg(v), W: s.fromProg(w),
	}
}

// UpdateTag is called by the interpreter after every executed block with a
// pointer to a PACKED state_tag_t (canon_interface.hh packs it), valid only
// for the duration of this synchronous callback — copy it. It becomes the
// state tag attached to subsequently queued motion segments, stratuMAK's
// equivalent of 2.9 emccanon's static _tag + tag_and_send.
func (c *Canon) UpdateTag(ptr uint64) {
	tag := copyPackedStateTag(ptr)
	if tag != nil {
		c.state.currentTag = tag
	}
}

func (c *Canon) UseToolLengthOffset(x, y, z, a, b, _c, u, v, w float64) {
	c.flushSegments()
	s := c.state
	// The interpreter passes tool offsets in program units (G20/G21-dependent:
	// interp_convert.cc applies USER_TO_PROGRAM_LEN before the canon call).
	// toolOffset lives in the internal mm domain (toAbsolute adds it to mm
	// coordinates), so convert like the C canon's FROM_PROG_LEN; angular
	// components are degrees in both domains.
	s.toolOffset = Pose{
		X: s.fromProg(x), Y: s.fromProg(y), Z: s.fromProg(z),
		A: a, B: b, C: _c,
		U: s.fromProg(u), V: s.fromProg(v), W: s.fromProg(w),
	}
}

// --- Action callbacks (push QueuedCmd to sequencer) ---

func (c *Canon) StraightTraverse(lineno int32, x, y, z, a, b, _c, u, v, w float64) {
	c.flushSegments()
	s := c.state
	from := s.endPoint
	pos := s.toAbsolute(x, y, z, a, b, _c, u, v, w)
	s.endPoint = pos

	c.emitTraverse(from, pos, lineno, 1, s.rotaryUnlockForTraverse) // EMC_MOTION_TYPE_TRAVERSE
}

// emitTraverse emits a rapid from → pos with the traverse semantics shared by
// StraightTraverse and ChangeTool: per-axis-blended limits (each participating
// axis at its own limit, coordinated — not the traj-global cap, matching C++
// getStraightVelocity/Acceleration), the zero-distance drop (2.9's
// `if(vel && acc)`), and the G95 sync bracket — a traverse must not run
// spindle-synched, and 2.9 stops/restarts the sync even around a dropped
// zero-length move. Reports whether the move was emitted.
func (c *Canon) emitTraverse(from, pos Pose, lineno, motionType, indexerJ int32) bool {
	s := c.state
	velMax, accMax, _, _ := c.task.straightLimits(from, pos)
	if s.feedMode != 0 {
		c.StopSpeedFeedSynch()
	}
	emitted := accMax != 0
	if emitted {
		if velMax <= 0 {
			velMax = s.linearFeedRate
		}
		c.enqueue(&LinearMoveCmd{
			Pos:          pos,
			Vel:          velMax,
			IniMaxVel:    velMax,
			Acc:          accMax,
			MotionType:   motionType,
			ID:           c.allocSerial(lineno),
			FeedMmPerMin: 0, // traverse: no programmed feed
			IndexerJ:     indexerJ,
		})
	}
	if s.feedMode != 0 {
		c.StartSpeedFeedSynch(s.spindleNum, s.feedPerRev, 1)
	}
	return emitted
}

func (c *Canon) StraightFeed(lineno int32, x, y, z, a, b, _c, u, v, w float64) {
	s := c.state
	pos := s.toAbsolute(x, y, z, a, b, _c, u, v, w)
	// Buffered through the naive-CAM chain (2.9 STRAIGHT_FEED → see_segment):
	// emission — vel/acc blend, the zero-distance drop, endPoint advance —
	// happens in flushSegments, possibly merged with adjacent colinear feeds
	// when G64 Q is active.
	c.seeSegment(lineno, pos)
}

// feedLimits computes the commanded velocity, per-axis-blended max velocity
// (ini_maxvel), and blended acceleration for a feed move, matching the C++
// canon: ini_maxvel is the per-axis blend; vel is that blend clamped to the
// programmed feed rate (linear or angular depending on the move); acc is the
// per-axis-blended acceleration. Returns the selected programmed feed too (for
// feed_mm_per_min). A move to nowhere falls back to the programmed feed rate.
func (c *Canon) feedLimits(from, to Pose) (vel, iniMaxVel, acc, feed float64) {
	s := c.state
	velMax, accMax, cartesian, angular := c.task.straightLimits(from, to)
	feed = s.linearFeedRate
	if angular && !cartesian {
		feed = s.angularFeedRate
	}
	iniMaxVel = velMax
	if iniMaxVel <= 0 {
		iniMaxVel = feed
	}
	vel = iniMaxVel
	if vel > feed {
		vel = feed
	}
	return vel, iniMaxVel, accMax, feed
}

func (c *Canon) ArcFeed(lineno int32, firstEnd, secondEnd, firstAxis, secondAxis float64,
	rotation int32, axisEndPoint, a, b, _c, u, v, w float64) {

	s := c.state

	// Naive-CAM arc flattening (2.9 ARC_FEED head): in the XY plane under
	// G64-continuous, an arc whose chord deviation is below the Q tolerance is
	// replaced by two chained straight segments (arc midpoint + endpoint) so it
	// merges with surrounding micro-segments instead of breaking the chain.
	// With Q unset (tol 0) the deviation test is never satisfied. The start
	// point is the last CHAINED point when a chain is open (2.9 get_last_pos).
	if s.activePlane == CanonPlaneXY && s.motionMode == CanonContinuous {
		lp := c.lastChainedPos()
		fpos := s.toAbsolute(firstEnd, secondEnd, axisEndPoint, a, b, _c, u, v, w)
		fcenter := s.toAbsoluteXYZ(firstAxis, secondAxis, axisEndPoint)
		if dev, mx, my := chordDeviation(lp.X, lp.Y, fpos.X, fpos.Y, fcenter.X, fcenter.Y, rotation); dev < s.naivecamTol {
			// Midpoint averages against the chain-start endpoint, exactly like
			// 2.9 (which averages ABCUVW/Z with canon.endPoint, not the last
			// chained point).
			mid := Pose{
				X: mx, Y: my, Z: (lp.Z + fpos.Z) / 2,
				A: (s.endPoint.A + fpos.A) / 2,
				B: (s.endPoint.B + fpos.B) / 2,
				C: (s.endPoint.C + fpos.C) / 2,
				U: (s.endPoint.U + fpos.U) / 2,
				V: (s.endPoint.V + fpos.V) / 2,
				W: (s.endPoint.W + fpos.W) / 2,
			}
			c.seeSegment(lineno, mid)
			c.seeSegment(lineno, fpos)
			return
		}
	}

	// Real arc: flush any open chain first (2.9 flushes before emitting), so
	// `from` below is the true current position.
	c.flushSegments()
	from := s.endPoint

	// Convert arc endpoints and center based on active plane.
	// The interpreter passes first_axis/second_axis as ABSOLUTE center
	// coordinates in program units (same coordinate frame as endpoints).
	var pos Pose
	var center Cartesian
	var normal Cartesian

	switch s.activePlane {
	case CanonPlaneXY:
		pos = s.toAbsolute(firstEnd, secondEnd, axisEndPoint, a, b, _c, u, v, w)
		center = s.toAbsoluteXYZ(firstAxis, secondAxis, axisEndPoint)
		normal = Cartesian{X: 0, Y: 0, Z: 1}
	case CanonPlaneXZ:
		pos = s.toAbsolute(secondEnd, axisEndPoint, firstEnd, a, b, _c, u, v, w)
		center = s.toAbsoluteXYZ(secondAxis, axisEndPoint, firstAxis)
		normal = Cartesian{X: 0, Y: 1, Z: 0}
	case CanonPlaneYZ:
		pos = s.toAbsolute(axisEndPoint, firstEnd, secondEnd, a, b, _c, u, v, w)
		center = s.toAbsoluteXYZ(axisEndPoint, firstAxis, secondAxis)
		normal = Cartesian{X: 1, Y: 0, Z: 0}
	default:
		pos = s.toAbsolute(firstEnd, secondEnd, axisEndPoint, a, b, _c, u, v, w)
		center = s.toAbsoluteXYZ(firstAxis, secondAxis, axisEndPoint)
		normal = Cartesian{X: 0, Y: 0, Z: 1}
	}

	s.endPoint = pos

	// C canon: turn = rotation-1 for positive, rotation for negative.
	turn := rotation
	if rotation > 0 {
		turn = rotation - 1
	}

	// Per-axis + centripetal-limited arc velocity/acceleration (matches C++
	// ARC_FEED). Bounds the feed by the planar axes' limits, the centripetal
	// cap on the arc radius, and the helical/aux-axis traversal time.
	arcVel, arcIniMaxVel, arcAcc := c.task.arcLimits(from, pos, center, s.activePlane, rotation, s.linearFeedRate)
	cmd := &CircularMoveCmd{
		Pos:          pos,
		Center:       center,
		Normal:       normal,
		Turn:         turn,
		Vel:          arcVel,
		IniMaxVel:    arcIniMaxVel,
		Acc:          arcAcc,
		MotionType:   3, // EMC_MOTION_TYPE_ARC
		ID:           c.allocSerial(lineno),
		FeedMmPerMin: s.linearFeedRate * 60,
	}
	c.enqueue(cmd)
}

func (c *Canon) RigidTap(lineno int32, x, y, z, scale float64) {
	c.flushSegments()
	s := c.state
	from := s.endPoint
	pos := s.toAbsolute(x, y, z, 0, 0, 0, 0, 0, 0)

	// Rigid-tap Z velocity is dictated by spindle synchronization, not the F
	// word: use the per-axis straight-move max (unclamped by feed) for both vel
	// and ini_maxvel, matching C++ RIGID_TAP (getStraightVelocity for both). If
	// this were clamped to the feed rate, tp's position-sync phase — which caps
	// target_vel at tc->maxvel — would throttle a fast tap to a slow active F
	// and break the thread / the tap.
	velMax, accMax, _, _ := c.task.straightLimits(from, pos)
	if velMax <= 0 {
		velMax = s.linearFeedRate
	}
	cmd := &RigidTapCmd{
		Pos:          pos,
		Vel:          velMax,
		Acc:          accMax,
		Scale:        scale,
		ID:           c.allocSerial(lineno),
		FeedMmPerMin: s.linearFeedRate * 60,
	}
	c.enqueue(cmd) // RigidTapCmd.Precondition drains preceding motion (D7)
}

func (c *Canon) StraightProbe(lineno int32, x, y, z, a, b, _c, u, v, w float64, probeType uint8) {
	c.flushSegments()
	s := c.state
	pos := s.toAbsolute(x, y, z, a, b, _c, u, v, w)

	vel, iniMaxVel, acc, _ := c.feedLimits(s.endPoint, pos)
	cmd := &ProbeCmd{
		Pos:          pos,
		Vel:          vel,
		IniMaxVel:    iniMaxVel,
		Acc:          acc,
		MotionType:   4, // EMC_MOTION_TYPE_PROBING
		ProbeType:    probeType,
		ID:           c.allocSerial(lineno),
		FeedMmPerMin: s.linearFeedRate * 60,
	}
	c.enqueue(cmd) // ProbeCmd.Precondition drains preceding motion (D7)
}

// Motion-drain barriers are declared per command via Precondition() and applied
// by the sequencer before it executes that command (D7): the ops that must act
// *at* a point rather than blend with earlier motion — dwell, probe, rigid tap,
// spindle on/off/speed, coolant, orient — set Precondition()==WaitMotion on the
// queued command, so the canon just enqueues. Standalone flush points with no
// attached command (M0/M1 stop, M2 end, M6 change) still enqueue
// waitForMotionSingleton directly. (Coordinate/offset changes need no barrier —
// they are applied canon-side to subsequent move endpoints, not sent to motion.)

func (c *Canon) Dwell(lineno int32, seconds float64) {
	c.flushSegments()
	// lineno is carried for the status/preview record only — a dwell queues no
	// motion segment of its own, so nothing here consumes it.
	_ = lineno
	c.enqueue(&DwellCmd{Seconds: seconds}) // G4: DwellCmd.Precondition drains first
}

func (c *Canon) Stop() {
	c.flushSegments()
	c.enqueue(waitForMotionSingleton)
}

func (c *Canon) Finish() {
	c.flushSegments()
	c.enqueue(waitForMotionSingleton)
}

// spindleCommand builds the SpindleOn command for a spindle turning in the
// given direction, computing the constant-surface-speed factor when G96 is
// active. Ports the shared body of C++ START_SPINDLE_CW/CCW and
// SET_SPINDLE_SPEED. In CSS mode the commanded speed is the max-RPM cap, the
// factor carries the surface-speed constant, and the offset is the X tool-tip
// offset motion needs to convert radius→RPM.
func (c *Canon) spindleCommand(spindle, dir, waitForAtspeed int32) *SpindleOnCmd {
	s := c.state
	cmd := &SpindleOnCmd{Spindle: spindle, WaitFlag: waitForAtspeed}
	if s.spindleCssMax[spindle] != 0 {
		k := 1000.0 / (2 * math.Pi)
		if s.lengthUnits == CanonUnitsInches {
			// Motion computes RPM as css_factor/offset_mm and works in mm, so the
			// inch-mode factor must be scaled to mm (TO_EXT_LEN(25.4)) — matching
			// C++ 12/(2π)·speed·TO_EXT_LEN. Without the 25.4 the css_factor is
			// 25.4× too small and a G20 G96 spindle runs that much too slow.
			k = 12.0 / (2 * math.Pi) * 25.4
		}
		cssFactor := k * s.spindleSpeed[spindle]
		cmd.Speed = float64(dir) * s.spindleCssMax[spindle]
		cmd.CSSFactor = float64(dir) * cssFactor
		cmd.CSSMax = s.g5xOffset.X + s.g92Offset.X + s.toolOffset.X
	} else {
		cmd.Speed = float64(dir) * s.spindleSpeed[spindle]
	}
	return cmd
}

func (c *Canon) StartSpindleClockwise(spindle, waitForAtspeed int32) {
	c.flushSegments()
	c.state.spindleDir[spindle] = 1
	c.state.spindleWait[spindle] = waitForAtspeed
	c.enqueue(c.spindleCommand(spindle, 1, waitForAtspeed)) // M3: SpindleOnCmd.Precondition drains first
}

func (c *Canon) StartSpindleCounterclockwise(spindle, waitForAtspeed int32) {
	c.flushSegments()
	c.state.spindleDir[spindle] = -1
	c.state.spindleWait[spindle] = waitForAtspeed
	c.enqueue(c.spindleCommand(spindle, -1, waitForAtspeed)) // M4
}

func (c *Canon) SetSpindleSpeed(spindle int32, rpm float64) {
	c.flushSegments()
	s := c.state
	s.spindleSpeed[spindle] = math.Abs(rpm)
	// Only retune a spindle that is actually turning. A bare S word with the
	// spindle stopped (dir==0) must store the speed only — enqueuing a spindle
	// command here would send SpindleOnCmd{Speed:0}, whose motion handler
	// hardcodes state=1 and so enables the drive at zero speed and releases the
	// brake. C++ SET_SPINDLE_SPEED sends state=0 for a stopped spindle; M3/M4
	// applies the stored speed when it starts the spindle.
	if s.spindleDir[spindle] == 0 {
		return
	}
	// Re-issue the spindle command so a running spindle retunes and CSS is
	// recomputed, matching C++ SET_SPINDLE_SPEED (which re-emits for a running
	// spindle). The C++ path reuses the last spindle command's stale
	// wait-for-at-speed flag.
	// S: SpindleOnCmd.Precondition drains preceding motion before the retune.
	c.enqueue(c.spindleCommand(spindle, s.spindleDir[spindle], s.spindleWait[spindle]))
}

// clearSpindleRunState forgets how the spindles were running without
// forgetting how fast they were told to run. Called wherever the task
// broadcasts SpindleOff(-1) to stop every spindle.
//
// spindleDir is what SetSpindleSpeed consults to decide whether a bare S word
// is a retune of a turning spindle or only a stored setting, so a direction
// that outlives the spindle it described turns the next S into an M3 nobody
// typed: "S1000 M3", machine off, machine on, "S1000" -- and the spindle
// starts. The machine-off already stopped the spindle and reset the
// interpreter; the canon has to forget it too, or it is the one component
// still claiming the spindle is turning.
//
// The commanded speed is deliberately kept. S is a modal setting an operator
// expects to survive the switch, and Interp::synch reads it back through
// GetExternalSpeed; only the running/stopped state belongs to the machine that
// was just switched off. spindleCssMax goes with the direction because synch
// forces the interpreter's spindle_mode back to CONSTANT_RPM (G97): leaving
// the canon in CSS would have the two disagree, and the next M3 would run on a
// surface-speed factor the interpreter no longer believes in.
//
// The caller must own the canon: be the interpreter goroutine, or hold cmdMu
// with the producer joined.
func (c *Canon) clearSpindleRunState() {
	for i := range c.state.spindleDir {
		c.state.spindleDir[i] = 0
		c.state.spindleWait[i] = 0
		c.state.spindleCssMax[i] = 0
	}
}

func (c *Canon) StopSpindleTurning(spindle int32) {
	c.flushSegments()
	c.state.spindleDir[spindle] = 0
	// M5: SpindleOffCmd.Precondition drains preceding motion first.
	c.enqueue(&SpindleOffCmd{Spindle: spindle})
}

func (c *Canon) OrientSpindle(spindle int32, orientation float64, mode int32) {
	c.flushSegments()
	// M19: SpindleOrientCmd.Precondition drains preceding motion first.
	c.enqueue(&SpindleOrientCmd{Spindle: spindle, Orientation: orientation, Mode: mode})
}

func (c *Canon) WaitSpindleOrientComplete(spindle int32, timeout float64) {
	c.flushSegments()
	c.enqueue(&WaitSpindleOrientedCmd{Spindle: spindle, Timeout: timeout})
}

func (c *Canon) SelectTool(tool int32) {
	// T word — record selected tool for subsequent M6
	c.enqueue(&ToolPrepareCmd{Tool: tool})
}

func (c *Canon) StartChange() {
	c.flushSegments()
	// M6 start — wait for motion to complete first
	c.enqueue(waitForMotionSingleton)
}

func (c *Canon) ChangeTool(lineno int32, slot int32) {
	c.flushSegments()
	// 2.9 CHANGE_TOOL (emccanon.cc): optional traverse to
	// [EMCIO]TOOL_CHANGE_POSITION — absolute machine coordinates, no offset
	// transform — before the tool change itself. Unspecified components keep
	// the current end point.
	if n := c.task.toolChangePosLen; n > 0 {
		s := c.state
		from := s.endPoint
		pos := from
		p := c.task.toolChangePos
		pos.X, pos.Y, pos.Z = p[0], p[1], p[2]
		if n > 3 {
			pos.A, pos.B, pos.C = p[3], p[4], p[5]
		}
		if n > 6 {
			pos.U, pos.V, pos.W = p[6], p[7], p[8]
		}
		// The M6's own line, not whatever moved last: this traverse belongs
		// to the tool change, and before the canon carried a line number here
		// it was filed under the preceding motion's.
		if c.emitTraverse(from, pos, lineno, 4, -1) { // EMC_MOTION_TYPE_TOOLCHANGE
			s.endPoint = pos
		}
	}
	c.enqueue(&ToolChangeCmd{})
}

// Flood/Mist: the *OnCmd/*OffCmd declare Precondition()==WaitMotion, so the
// sequencer drains preceding motion before switching coolant (M7/M8/M9).
func (c *Canon) FloodOn()  { c.flushSegments(); c.state.floodOn = true; c.enqueue(&FloodOnCmd{}) }
func (c *Canon) FloodOff() { c.flushSegments(); c.state.floodOn = false; c.enqueue(&FloodOffCmd{}) }
func (c *Canon) MistOn()   { c.flushSegments(); c.state.mistOn = true; c.enqueue(&MistOnCmd{}) }
func (c *Canon) MistOff()  { c.flushSegments(); c.state.mistOn = false; c.enqueue(&MistOffCmd{}) }

// The override enables are modal (M48-M51) and reach motion in program
// order. Inside a tapping cycle they are tracked but not sent: motion
// suspends both overrides for the cycle's segments anyway (TAP_ACTIVE), and a
// pair that was never sent cannot be left half-applied by an abort that drops
// the closing enable from the queue.
func (c *Canon) EnableFeedOverride() {
	c.flushSegments()
	c.state.feedOverrideEnabled = true
	if !c.state.tapping {
		c.enqueue(&FeedOverrideEnableCmd{Enable: true})
	}
}

func (c *Canon) DisableFeedOverride() {
	c.flushSegments()
	c.state.feedOverrideEnabled = false
	if !c.state.tapping {
		c.enqueue(&FeedOverrideEnableCmd{Enable: false})
	}
}

// The speed-override calls used to stop at the flag, so M51 P0 never reached
// motion and a G84 ran under a live spindle override.
//
// Motion has one spindle-scale enable for all spindles (SS_ENABLED, as in
// 2.9), so disabling it for one spindle disables it for every spindle.
func (c *Canon) EnableSpeedOverride(spindle int32) {
	c.flushSegments()
	c.state.speedOverrideEnabled[spindle] = true
	if !c.state.tapping {
		c.enqueue(&SpeedOverrideEnableCmd{Spindle: spindle, Enable: true})
	}
}

func (c *Canon) DisableSpeedOverride(spindle int32) {
	c.flushSegments()
	c.state.speedOverrideEnabled[spindle] = false
	if !c.state.tapping {
		c.enqueue(&SpeedOverrideEnableCmd{Spindle: spindle, Enable: false})
	}
}

// StartTappingCycle / StopTappingCycle bracket a floating-tap cycle. Motion
// suspends the feed and spindle overrides and defers the feed and spindle
// inhibits for the segments queued in between (TAP_ACTIVE): Z is fed at a
// rate matched to the spindle, not locked to it, so changing or stopping
// either side alone overloads the holder.
func (c *Canon) StartTappingCycle() {
	c.flushSegments()
	c.state.tapping = true
	c.state.tapSavedFeed = c.state.feedOverrideEnabled
	c.state.tapSavedSpeed = c.state.speedOverrideEnabled
	c.enqueue(&TapCycleCmd{Active: true})
}

func (c *Canon) StopTappingCycle() {
	c.flushSegments()
	c.state.tapping = false
	c.enqueue(&TapCycleCmd{Active: false})
}

func (c *Canon) EnableFeedHold() {
	c.flushSegments()
	c.state.feedHoldEnabled = true
	c.enqueue(&FeedHoldEnableCmd{Enable: true})
}

func (c *Canon) DisableFeedHold() {
	c.flushSegments()
	c.state.feedHoldEnabled = false
	c.enqueue(&FeedHoldEnableCmd{Enable: false})
}

func (c *Canon) EnableAdaptiveFeed() {
	c.flushSegments()
	c.state.adaptiveFeedEnabled = true
	c.enqueue(&AdaptiveFeedEnableCmd{Enable: true})
}

func (c *Canon) DisableAdaptiveFeed() {
	c.flushSegments()
	c.state.adaptiveFeedEnabled = false
	c.enqueue(&AdaptiveFeedEnableCmd{Enable: false})
}

func (c *Canon) SetMotionOutputBit(index int32) {
	c.flushSegments()
	c.enqueue(&SetDoutSyncCmd{Index: index, StartValue: 1, EndValue: 1})
}

func (c *Canon) ClearMotionOutputBit(index int32) {
	c.flushSegments()
	c.enqueue(&SetDoutSyncCmd{Index: index, StartValue: 0, EndValue: 0})
}

func (c *Canon) SetAuxOutputBit(index int32) {
	c.flushSegments()
	c.enqueue(&SetDoutCmd{Index: index, Value: 1})
}

func (c *Canon) ClearAuxOutputBit(index int32) {
	c.flushSegments()
	c.enqueue(&SetDoutCmd{Index: index, Value: 0})
}

func (c *Canon) SetMotionOutputValue(index int32, value float64) {
	c.flushSegments()
	c.enqueue(&SetAoutSyncCmd{Index: index, StartValue: value, EndValue: value})
}

func (c *Canon) SetAuxOutputValue(index int32, value float64) {
	c.flushSegments()
	c.enqueue(&SetAoutCmd{Index: index, Value: value})
}

func (c *Canon) ProgramStop() {
	c.flushSegments()
	c.enqueue(&ProgramStopCmd{})
}

func (c *Canon) OptionalProgramStop() {
	c.flushSegments()
	// Always enqueue: OptionalProgramStopCmd evaluates the operator's optional-
	// stop toggle (t.optionalStop, set by the UI/halui) at execution time,
	// matching 2.9 GET_OPTIONAL_PROGRAM_STOP. The interpreter-owned canon field
	// c.state.optionalProgramStop was never synced from the task flag, so gating
	// on it here made M1 a no-op regardless of the toggle.
	c.enqueue(&OptionalProgramStopCmd{})
}

func (c *Canon) ProgramEnd() {
	c.flushSegments()
	c.enqueue(waitForMotionSingleton)
}

func (c *Canon) Comment(s string) {}
func (c *Canon) Message(s string) {
	c.flushSegments()
	// (MSG,...)/(DEBUG,...): publish to the operator-display channel. Enqueued
	// (not fired inline during read-ahead) so the message appears in program
	// order relative to motion, matching C++ MESSAGE() which emits
	// EMC_OPERATOR_DISPLAY into the interp_list (emccanon.cc:2362). The message
	// is logged once at execute time (operatorDisplay); logging here too would
	// double-log AND fire ahead of program order, the very thing the queued
	// DisplayMsgCmd exists to avoid.
	c.enqueue(&DisplayMsgCmd{Text: s})
}
func (c *Canon) LogMsg(s string)    {}
func (c *Canon) Logopen(s string)   {}
func (c *Canon) Logappend(s string) {}
func (c *Canon) Logclose()          {}

func (c *Canon) CanonError(msg string) {
	c.flushSegments()
	c.task.logger.Error("canon error", "msg", msg)
}

// DisplayMsgCmd publishes a G-code operator-display message ((MSG,...)) when
// the sequencer reaches it, so it appears in program order relative to motion.
type DisplayMsgCmd struct{ Text string }

func (c *DisplayMsgCmd) Execute(t *Task) error { t.operatorDisplay(c.Text); return nil }
func (c *DisplayMsgCmd) Wait() WaitType        { return WaitNone }
func (c *DisplayMsgCmd) String() string        { return "DisplayMsg" }

func (c *Canon) SetBlockDelete(enabled int32) {
	c.state.blockDelete = enabled != 0
}

func (c *Canon) GetBlockDelete() (int32, error) {
	// Read the operator's block-delete toggle (t.blockDelete, set by UI/halui) —
	// the interpreter reads this per line to decide whether to skip "/" lines.
	// The interpreter-owned c.state.blockDelete was never synced from the task
	// flag, so "/" lines were never skipped regardless of the toggle.
	c.task.mu.Lock()
	on := c.task.blockDelete
	c.task.mu.Unlock()
	if on {
		return 1, nil
	}
	return 0, nil
}

func (c *Canon) SetOptionalProgramStop(enabled int32) {
	c.state.optionalProgramStop = enabled != 0
}

func (c *Canon) GetOptionalProgramStop() (int32, error) {
	c.task.mu.Lock()
	on := c.task.optionalStop
	c.task.mu.Unlock()
	if on {
		return 1, nil
	}
	return 0, nil
}

func (c *Canon) OnReset() {
	// The C canon's ON_RESET only drops queued segments — it does NOT
	// reinitialize state like feed rate, spindle speed, etc.  Those must
	// persist across interpreter resets (which happen on every mode switch
	// to Manual) so that MDI state is preserved between commands.
	// InitCanon() must only be called during true initialization.
	c.dropSegments()
	// A reset with the read-ahead inside a tapping cycle drops the cycle's
	// closing calls, so its override flags would stay at "disabled" and be
	// read back into the interpreter by the next synch. Motion was never
	// told (see EnableFeedOverride), and the abort ended its side of the
	// cycle, so only the flags need restoring.
	if c.state.tapping {
		c.state.feedOverrideEnabled = c.state.tapSavedFeed
		c.state.speedOverrideEnabled = c.state.tapSavedSpeed
		c.state.tapping = false
	}
}

func (c *Canon) TurnProbeOn() {
	// Matches C++ TURN_PROBE_ON, which appends CLEAR_PROBE_TRIPPED_FLAG to the
	// interp_list so the motion probe-tripped flag is cleared in program order
	// at the start of each probe, before the STRAIGHT_PROBE move.
	c.enqueue(&ClearProbeFlagsCmd{})
}
func (c *Canon) TurnProbeOff() {}

func (c *Canon) StartSpeedFeedSynch(spindle int32, feedPerRev float64, velocityMode int32) {
	c.flushSegments()
	// Sync state is separate from the feed mode (2.9 canon.spindle[n].synched
	// vs canon.feed_mode): G33/G76/rigid-tap sync (velocityMode 0) does not
	// imply G95, and stopping sync must not clear a modal G95.
	c.state.synched = true
	c.state.spindleNum = spindle
	c.enqueue(&SpindleSyncCmd{
		Sync:       c.state.fromProg(feedPerRev),
		MotionType: velocityMode,
	})
}

func (c *Canon) StopSpeedFeedSynch() {
	c.flushSegments()
	c.state.synched = false
	c.enqueue(&SpindleSyncCmd{Sync: 0, MotionType: 0})
}

// --- Stub methods (required by canon_callbacks_t, not yet fully implemented) ---

func (c *Canon) ClampAxis(axis int32)   {}
func (c *Canon) UnclampAxis(axis int32) {}
func (c *Canon) PalletShuttle()         {}

func (c *Canon) WaitInput(index, inputType, waitType int32, timeout float64) (int32, error) {
	c.flushSegments()
	// M66: wait for a digital/analog input condition.
	// inputType: 1=digital, 2=analog; waitType: 0=immediate, 1=rise, 2=fall,
	// 3=high, 4=low; timeout in seconds (0 = immediate read).
	//
	// The wait is QUEUED (WaitInputCmd), not run inline here, so it executes in
	// program order — after the preceding motion drains — instead of during
	// interpreter readahead. This matches C++ WAIT, which appends the wait to
	// interp_list and returns immediately (0), letting the interpreter yield
	// INTERP_EXECUTE_FINISH; the captured value is read post-drain via the
	// GET_EXTERNAL_*_INPUT getters. Only the out-of-range check is immediate.
	if index < 0 || index >= 64 {
		return -1, nil // matches C++ WAIT bounds check (EMCMOT_MAX_DIO/AIO)
	}
	c.enqueue(&WaitInputCmd{Index: index, InputType: inputType, WaitType: waitType, Timeout: timeout})
	return 0, nil
}

func (c *Canon) LockRotary(lineno, joint int32) (int32, error) {
	c.state.rotaryUnlockForTraverse = -1
	return 0, nil
}

func (c *Canon) UnlockRotary(lineno, joint int32) (int32, error) {
	// Enqueue a zero-length traverse to interrupt blending and reach final
	// position before unlocking (matches C canon UNLOCK_ROTARY behavior).
	s := c.state
	// 2.9 UNLOCK_ROTARY sync-brackets this traverse under G95 too.
	if s.feedMode != 0 {
		c.StopSpeedFeedSynch()
	}
	cmd := &LinearMoveCmd{
		Pos:          s.endPoint,
		Vel:          1,
		IniMaxVel:    1,
		Acc:          1,
		MotionType:   1, // EMC_MOTION_TYPE_TRAVERSE
		ID:           c.allocSerial(lineno),
		FeedMmPerMin: 0,
		IndexerJ:     -1,
	}
	c.enqueue(cmd)
	if s.feedMode != 0 {
		c.StartSpeedFeedSynch(s.spindleNum, s.feedPerRev, 1)
	}
	// The next traverse will carry this joint number for unlock/lock.
	c.state.rotaryUnlockForTraverse = joint
	return 0, nil
}

func (c *Canon) SetParameterFileName(name string) {
	c.parameterFileName = name
}

func (c *Canon) SetSpindleMode(spindle int32, cssMax float64) {
	// G96 D<cssMax> enables constant surface speed (cap in RPM); G97 sets 0.
	c.state.spindleCssMax[spindle] = math.Abs(cssMax)
}

func (c *Canon) SetToolTableEntry(pocket, toolno int32, ox, oy, oz, oa, ob, oc, ou, ov, ow, diameter, frontangle, backangle float64, orientation int32) {
	c.flushSegments()
	// Make the write visible to the interpreter's own on-demand reads before
	// the queued store write executes — see canon_tooltable_pending.go.
	c.recordPendingTool(pocket, toolno, ox, oy, oz, oa, ob, oc, ou, ov, ow,
		diameter, frontangle, backangle, orientation)
	c.enqueue(&SetToolTableEntryCmd{
		Pocket: pocket, Toolno: toolno,
		X: ox, Y: oy, Z: oz, A: oa, B: ob, C: oc, U: ou, V: ov, W: ow,
		Diameter: diameter, Frontangle: frontangle, Backangle: backangle,
		Orientation: orientation,
	})
}

func (c *Canon) ReloadTooldata() {
	c.flushSegments()
	c.enqueue(&ReloadTooldataCmd{})
}

// ChangeToolNumber is M61 Q<n>. The interp resolves the tool number to a tool
// table SLOT and sends that (interp_convert.cc:
// change_tool_number(settings->current_pocket)), so io can read the tool's
// record straight out of the table.
func (c *Canon) ChangeToolNumber(idx int32) {
	c.flushSegments()
	c.enqueue(&ChangeToolNumberCmd{Number: idx})
}

func (c *Canon) NurbsFeed(lineno int32, controlPoints []ControlPoint, k uint32) {
	c.flushSegments()
	n := uint32(len(controlPoints)) - 1
	umax := float64(n - k + 2)
	div := uint32(len(controlPoints)) * 4
	knotVector := nurbsKnotVector(n, k)

	p0 := nurbsPoint(0, k, controlPoints, knotVector)
	p0t := nurbsTangent(0, k, n, controlPoints, knotVector)

	for i := uint32(1); i <= div; i++ {
		u := umax * float64(i) / float64(div)
		p1 := nurbsPoint(u, k, controlPoints, knotVector)
		p1t := nurbsTangent(u, k, n, controlPoints, knotVector)
		c.nurbsBiarc(lineno, p0.X, p0.Y, p0t.X, p0t.Y, p1.X, p1.Y, p1t.X, p1t.Y)
		p0 = p1
		p0t = p1t
	}
}

// ControlPoint is an alias for the generated canon.ControlPoint type.
type ControlPoint = canon.ControlPoint

// --- NURBS helper functions ---

// nurbsKnotVector creates a uniform knot vector for a B-spline of degree k-1
// with n+1 control points.
func nurbsKnotVector(n, k uint32) []uint32 {
	kv := make([]uint32, 0, n+k+1)
	for i := uint32(0); i <= n+k; i++ {
		if i < k {
			kv = append(kv, 0)
		} else if i <= n {
			kv = append(kv, i-k+1)
		} else {
			kv = append(kv, n-k+2)
		}
	}
	return kv
}

// nurbsBasis evaluates the B-spline basis function N_{i,k}(u) recursively.
func nurbsBasis(i, k uint32, u float64, kv []uint32) float64 {
	if k == 1 {
		if u >= float64(kv[i]) && u <= float64(kv[i+1]) {
			return 1
		}
		return 0
	}
	denom1 := float64(kv[i+k-1] - kv[i])
	denom2 := float64(kv[i+k] - kv[i+1])
	var result float64
	if denom1 != 0 {
		result += (u - float64(kv[i])) * nurbsBasis(i, k-1, u, kv) / denom1
	}
	if denom2 != 0 {
		result += (float64(kv[i+k]) - u) * nurbsBasis(i+1, k-1, u, kv) / denom2
	}
	return result
}

// nurbsRden computes the rational denominator sum(N_i * W_i).
func nurbsRden(u float64, k uint32, pts []ControlPoint, kv []uint32) float64 {
	var d float64
	for i := uint32(0); i < uint32(len(pts)); i++ {
		d += nurbsBasis(i, k, u, kv) * pts[i].W
	}
	return d
}

// nurbsPoint evaluates the NURBS curve at parameter u.
func nurbsPoint(u float64, k uint32, pts []ControlPoint, kv []uint32) ControlPoint {
	den := nurbsRden(u, k, pts, kv)
	var p ControlPoint
	for i := uint32(0); i < uint32(len(pts)); i++ {
		basis := nurbsBasis(i, k, u, kv) * pts[i].W / den
		p.X += pts[i].X * basis
		p.Y += pts[i].Y * basis
	}
	return p
}

// nurbsTangent evaluates the tangent direction at parameter u using finite differences.
func nurbsTangent(u float64, k, n uint32, pts []ControlPoint, kv []uint32) ControlPoint {
	const du = 1e-5
	umax := float64(n - k + 2)
	ulo := math.Max(0, u-du)
	uhi := math.Min(umax, u+du)
	p1 := nurbsPoint(ulo, k, pts, kv)
	p3 := nurbsPoint(uhi, k, pts, kv)
	span := uhi - ulo
	t := ControlPoint{X: (p3.X - p1.X) / span, Y: (p3.Y - p1.Y) / span}
	h := math.Hypot(t.X, t.Y)
	if h != 0 {
		t.X /= h
		t.Y /= h
	}
	return t
}

// nurbsBiarc approximates a curve segment between two points with known tangents
// using a biarc (two circular arcs). Falls back to a straight line if degenerate.
func (c *Canon) nurbsBiarc(lineno int32, p0x, p0y, tsx, tsy, p4x, p4y, tex, tey float64) {
	// Normalize tangents
	h := math.Hypot(tsx, tsy)
	if h != 0 {
		tsx /= h
		tsy /= h
	}
	h = math.Hypot(tex, tey)
	if h != 0 {
		tex /= h
		tey /= h
	}

	r := 1.0
	vx := p0x - p4x
	vy := p0y - p4y
	cv := vx*vx + vy*vy
	b := 2 * (vx*(r*tsx+tex) + vy*(r*tsy+tey))
	a := 2 * r * (tsx*tex + tsy*tey - 1)

	discr := b*b - 4*a*cv
	if discr < 0 {
		return
	}
	disq := math.Sqrt(discr)
	beta1 := (-b - disq) / (2 * a)
	beta2 := (-b + disq) / (2 * a)
	if beta1 > 0 && beta2 > 0 {
		return
	}
	beta := math.Max(beta1, beta2)
	alpha := beta * r
	ab := alpha + beta

	p2x := (((p0x + alpha*tsx) * beta) + ((p4x - beta*tex) * alpha)) / ab
	p2y := (((p0y + alpha*tsy) * beta) + ((p4y - beta*tey) * alpha)) / ab
	p3x := p4x - beta*tex
	p3y := p4y - beta*tey
	tmx := p3x - p2x
	tmy := p3y - p2y
	h = math.Hypot(tmx, tmy)
	if h != 0 {
		tmx /= h
		tmy /= h
	}

	c.nurbsArc(lineno, p0x, p0y, p2x, p2y, tsx, tsy)
	c.nurbsArc(lineno, p2x, p2y, p4x, p4y, tmx, tmy)
}

// nurbsArc emits a single arc (or line) segment for NURBS approximation.
func (c *Canon) nurbsArc(lineno int32, x0, y0, x1, y1, dx, dy float64) {
	const small = 1e-6
	x := x1 - x0
	y := y1 - y0
	den := 2 * (y*dx - x*dy)

	// Get current other-axis positions in program coordinates
	s := c.state
	p := s.fromAbsolute(s.endPoint)

	if math.Abs(den) > small {
		r := -(x*x + y*y) / den
		cx := x0 + dy*r
		cy := y0 + (-dx)*r
		rotation := int32(1)
		if r >= 0 {
			rotation = -1
		}
		c.ArcFeed(lineno, x1, y1, cx, cy, rotation, p.Z, p.A, p.B, p.C, p.U, p.V, p.W)
	} else {
		c.StraightFeed(lineno, x1, y1, p.Z, p.A, p.B, p.C, p.U, p.V, p.W)
	}
}

// --- Internal helpers ---

// enqueued returns the running count of commands enqueued to the sequencer,
// used to detect whether an interp Execute queued anything (E5).
func (c *Canon) enqueued() int64 { return c.enqueueCount }

// enqueue queues cmd to the sequencer. It reports whether the command was
// actually accepted — false when discarding (run-from-line seek, abortInterp's
// ON_ABORT_COMMAND) or when the queue rejected it (teardown in progress) — so
// on-change emission caches (SetMotionControlMode's lastTerm*) only record
// state the sequencer really received. Most callers ignore the result.
func (c *Canon) enqueue(cmd QueuedCmd) bool {
	if c.discard {
		return false
	}
	c.enqueueCount++
	if err := c.task.EnqueueCmd(cmd); err != nil {
		c.task.logger.Error("canon enqueue failed", "cmd", cmd.String(), "err", err)
		// A dropped command during an in-progress abort/teardown is expected —
		// the producer keeps firing the rest of the block's canon callbacks into
		// the just-closed queue — so log only, no operator error (R5: the burst
		// was alarming UI noise on a user-initiated stop). Surface an operator
		// error only for an UNEXPECTED drop (sequencer not running at all), the
		// wedge case C3's message was meant for.
		if !errors.Is(err, errSeqAborted) {
			c.task.operatorError(fmt.Sprintf("Motion command dropped (sequencer stopped): %s", cmd.String()))
		}
		return false
	}
	return true
}

// --- Additional QueuedCmd types for canon ---

// RigidTapCmd queues a rigid tap.
type RigidTapCmd struct {
	Pos          Pose
	Vel          float64
	Acc          float64
	Scale        float64
	ID           int32
	FeedMmPerMin float64
}

func (c *RigidTapCmd) Execute(t *Task) error {
	return t.motion.RigidTap(c.Pos, c.Vel, c.Vel, c.Acc, c.Scale, c.ID, c.FeedMmPerMin)
}
func (c *RigidTapCmd) Wait() WaitType         { return WaitNone }
func (c *RigidTapCmd) Precondition() WaitType { return WaitMotion } // G33.1: no blend with approach
func (c *RigidTapCmd) String() string         { return fmt.Sprintf("RigidTap(id=%d)", c.ID) }
func (c *RigidTapCmd) LineID() int32          { return c.ID }

// ClearProbeFlagsCmd clears the motion probe-tripped flag (canon TURN_PROBE_ON).
type ClearProbeFlagsCmd struct{}

func (c *ClearProbeFlagsCmd) Execute(t *Task) error { return t.motion.ClearProbeFlags() }
func (c *ClearProbeFlagsCmd) Wait() WaitType        { return WaitNone }
func (c *ClearProbeFlagsCmd) String() string        { return "ClearProbeFlags" }

// ProbeCmd queues a probe move.
type ProbeCmd struct {
	Pos          Pose
	Vel          float64
	IniMaxVel    float64
	Acc          float64
	MotionType   int32
	ProbeType    uint8
	ID           int32
	FeedMmPerMin float64
}

func (c *ProbeCmd) Execute(t *Task) error {
	return t.motion.Probe(c.Pos, c.Vel, c.IniMaxVel, c.Acc, c.MotionType, c.ProbeType, c.ID, c.FeedMmPerMin)
}
func (c *ProbeCmd) Wait() WaitType         { return WaitMotion }
func (c *ProbeCmd) Precondition() WaitType { return WaitMotion } // G38: probe starts at the point
func (c *ProbeCmd) String() string         { return fmt.Sprintf("Probe(id=%d)", c.ID) }
func (c *ProbeCmd) LineID() int32          { return c.ID }

// SpindleOrientCmd orients a spindle.
type SpindleOrientCmd struct {
	Spindle     int32
	Orientation float64
	Mode        int32
}

func (c *SpindleOrientCmd) Execute(t *Task) error {
	return t.motion.SpindleOrient(c.Spindle, c.Orientation, c.Mode)
}
func (c *SpindleOrientCmd) Wait() WaitType         { return WaitNone }
func (c *SpindleOrientCmd) Precondition() WaitType { return WaitMotion } // M19: orient after motion
func (c *SpindleOrientCmd) String() string {
	return fmt.Sprintf("SpindleOrient(s=%d)", c.Spindle)
}

// WaitSpindleOrientedCmd waits for orient to complete.
type WaitSpindleOrientedCmd struct {
	Spindle int32
	Timeout float64
}

func (c *WaitSpindleOrientedCmd) Execute(t *Task) error { return nil }
func (c *WaitSpindleOrientedCmd) Wait() WaitType        { return WaitSpindleOriented }
func (c *WaitSpindleOrientedCmd) String() string        { return "WaitSpindleOriented" }

// MistOnCmd turns mist on.
type MistOnCmd struct{}

func (c *MistOnCmd) Execute(t *Task) error  { return t.io.CoolantMistOn() }
func (c *MistOnCmd) Wait() WaitType         { return WaitNone }
func (c *MistOnCmd) Precondition() WaitType { return WaitMotion }
func (c *MistOnCmd) String() string         { return "MistOn" }

// MistOffCmd turns mist off.
type MistOffCmd struct{}

func (c *MistOffCmd) Execute(t *Task) error  { return t.io.CoolantMistOff() }
func (c *MistOffCmd) Wait() WaitType         { return WaitNone }
func (c *MistOffCmd) Precondition() WaitType { return WaitMotion }
func (c *MistOffCmd) String() string         { return "MistOff" }

// SetMotionParamsCmd sets acceleration (when Acc>0) and the blending term
// condition. Traj velocity is not set here — the per-move feed rides in each
// LinearMove's vel, and the traj velocity is set at startup / on feed-override
// (matching the C canon, which never emits SET_VELOCITY per feed move).
type SetMotionParamsCmd struct {
	Acc       float64
	TermCond  int32
	Tolerance float64
}

func (c *SetMotionParamsCmd) Execute(t *Task) error {
	// Traj velocity is set at startup / on feed-override, not per move — the
	// per-move feed rides in each LinearMove's vel field (matching the C canon,
	// which emits SET_VELOCITY only on change, never per feed move). So this
	// pushes only acceleration and the blending term condition.
	if c.Acc > 0 {
		if err := t.motion.SetAcc(c.Acc); err != nil {
			return err
		}
	}
	return t.motion.SetTermCond(c.TermCond, c.Tolerance)
}
func (c *SetMotionParamsCmd) Wait() WaitType { return WaitNone }
func (c *SetMotionParamsCmd) String() string { return "SetMotionParams" }

// FeedOverrideEnableCmd enables/disables feed override.
type FeedOverrideEnableCmd struct{ Enable bool }

func (c *FeedOverrideEnableCmd) Execute(t *Task) error {
	v := int32(0)
	if c.Enable {
		v = 1
	}
	return t.motion.FeedScaleEnable(v)
}
func (c *FeedOverrideEnableCmd) Wait() WaitType { return WaitNone }
func (c *FeedOverrideEnableCmd) String() string { return "FeedOverrideEnable" }

// FeedHoldEnableCmd enables/disables feed hold.
type FeedHoldEnableCmd struct{ Enable bool }

func (c *FeedHoldEnableCmd) Execute(t *Task) error {
	v := int32(0)
	if c.Enable {
		v = 1
	}
	return t.motion.FeedHoldEnable(v)
}
func (c *FeedHoldEnableCmd) Wait() WaitType { return WaitNone }
func (c *FeedHoldEnableCmd) String() string { return "FeedHoldEnable" }

// SpeedOverrideEnableCmd enables/disables the spindle speed override (M51).
type SpeedOverrideEnableCmd struct {
	Spindle int32
	Enable  bool
}

func (c *SpeedOverrideEnableCmd) Execute(t *Task) error {
	return t.motion.SpindleScaleEnable(c.Spindle, boolToInt32(c.Enable))
}
func (c *SpeedOverrideEnableCmd) Wait() WaitType { return WaitNone }
func (c *SpeedOverrideEnableCmd) String() string { return "SpeedOverrideEnable" }

// TapCycleCmd enters/leaves a floating-tap cycle in motion (TAP_ACTIVE).
type TapCycleCmd struct{ Active bool }

func (c *TapCycleCmd) Execute(t *Task) error {
	t.seqTapping.Store(c.Active)
	return t.motion.TapCycleEnable(boolToInt32(c.Active))
}
func (c *TapCycleCmd) Wait() WaitType { return WaitNone }
func (c *TapCycleCmd) String() string { return "TapCycle" }

// AdaptiveFeedEnableCmd enables/disables adaptive feed.
type AdaptiveFeedEnableCmd struct{ Enable bool }

func (c *AdaptiveFeedEnableCmd) Execute(t *Task) error {
	v := int32(0)
	if c.Enable {
		v = 1
	}
	return t.motion.AdaptiveFeedEnable(v)
}
func (c *AdaptiveFeedEnableCmd) Wait() WaitType { return WaitNone }
func (c *AdaptiveFeedEnableCmd) String() string { return "AdaptiveFeedEnable" }

// WaitInputCmd implements M66 — wait for a digital/analog input condition.
// It is queued so it runs in program order: the preceding motion is drained
// first (so the input is sampled at the commanded point), then the input is
// polled for the requested edge/level until satisfied or timeout. The captured
// value is read by the interpreter afterwards via GET_EXTERNAL_*_INPUT.
type WaitInputCmd struct {
	Index     int32
	InputType int32 // 1=digital, 2=analog
	WaitType  int32 // 0=immediate, 1=rise, 2=fall, 3=high, 4=low
	Timeout   float64
}

// setInputTimeout records the M66 wait state for stat.task.input_timeout
// (0=none/cleared, 1=timed out, 2=waiting). Called from the sequencer goroutine.
func (t *Task) setInputTimeout(v int32) {
	t.mu.Lock()
	t.inputTimeout = v
	t.mu.Unlock()
}

// inputTimedOut reports whether the most recent M66 wait timed out
// (inputTimeout==1). The digital/analog input getters return -1 in that case,
// which the interpreter stores into #5399 so a program's timeout check
// (o100 if [#5399 LT 0]) fires. Mirrors C++ GET_EXTERNAL_*_INPUT, which returns
// -1 when task.input_timeout==1. The flag is not cleared here (as in C++): the
// next M66 overwrites it via setInputTimeout.
func (t *Task) inputTimedOut() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.inputTimeout == 1
}

// setUserDefinedResult records what the M100-M199 handler that just finished
// returned. Called from the sequencer goroutine when McodeCmd completes; read
// on the interpreter side by GetUserDefinedResult.
func (t *Task) setUserDefinedResult(v float64) {
	t.mu.Lock()
	t.userDefinedResult = v
	t.mu.Unlock()
}

func (c *WaitInputCmd) Execute(t *Task) error {
	// Drain preceding motion so the input is sampled at the commanded point.
	if err := t.waitMotionDone(); err != nil {
		return err
	}
	// Immediate read: nothing to wait for — the interpreter reads the value
	// post-drain via the getters. No timeout can occur (C++ input_timeout=0).
	if c.WaitType == 0 || c.Timeout <= 0 {
		t.setInputTimeout(0)
		return nil
	}
	// Arm the timeout flag (C++ sets input_timeout=2 while waiting).
	t.setInputTimeout(2)
	deadline := time.Now().Add(time.Duration(c.Timeout * float64(time.Second)))
	ticker := time.NewTicker(t.pollInterval())
	defer ticker.Stop()
	// Edge waits (rise/fall) are two-phase: the opposite level must be observed
	// before the target edge counts, so a signal already at the target level
	// from a previous cycle does NOT complete the wait immediately. Matches C++
	// WAIT_MODE_RISE/FALL, which first flips to WAIT_MODE_HIGH/LOW once the
	// opposite level is seen (emctaskmain.cc). sawOpposite latches that first
	// phase.
	var sawOpposite bool
	for {
		select {
		case <-t.seqAbort:
			t.setInputTimeout(0) // wait cancelled — not a timeout
			return context.Canceled
		case <-ticker.C:
			if t.status == nil {
				return nil
			}
			// Narrow accessor — reads just this one digital input instead of
			// snapshotting the whole MotionStatus every 10 ms (E3). Only digital
			// inputs reach this poll loop: the interp always sends analog inputs
			// as immediate (it rejects analog + non-immediate wait,
			// interp_convert.cc), so analog takes the WaitType==0 early return
			// above. Guard on digital so a future contract change can't sample
			// the wrong (digital) array for an analog index.
			// A read error skips only the condition check — NOT the deadline
			// check below (R4): otherwise persistent read errors would keep
			// looping and the M66 Q-timeout would never fire, blocking until
			// abort/estop.
			if c.InputType == 1 && c.Index >= 0 && c.Index < 64 {
				if di, err := t.status.GetSynchDi(c.Index); err == nil {
					high := di != 0
					var satisfied bool
					switch c.WaitType {
					case 3: // high (level)
						satisfied = high
					case 4: // low (level)
						satisfied = !high
					case 1: // rise (edge): observe low, then high
						if !high {
							sawOpposite = true
						} else if sawOpposite {
							satisfied = true
						}
					case 2: // fall (edge): observe high, then low
						if high {
							sawOpposite = true
						} else if sawOpposite {
							satisfied = true
						}
					}
					if satisfied {
						t.setInputTimeout(0) // condition met before timeout
						return nil
					}
				}
			}
			if time.Now().After(deadline) {
				t.setInputTimeout(1) // timeout occurred (C++ input_timeout=1)
				return nil           // interpreter reads the current input value
			}
		}
	}
}
func (c *WaitInputCmd) Wait() WaitType { return WaitNone }
func (c *WaitInputCmd) String() string {
	return fmt.Sprintf("WaitInput(idx=%d itype=%d wtype=%d to=%.2fs)", c.Index, c.InputType, c.WaitType, c.Timeout)
}

// SetDoutCmd sets a digital output immediately.
type SetDoutCmd struct {
	Index int32
	Value int32
}

func (c *SetDoutCmd) Execute(t *Task) error { return t.motion.SetDout(c.Index, c.Value) }
func (c *SetDoutCmd) Wait() WaitType        { return WaitNone }
func (c *SetDoutCmd) String() string        { return fmt.Sprintf("SetDout(%d=%d)", c.Index, c.Value) }

// SetDoutSyncCmd sets a digital output synchronized with motion.
type SetDoutSyncCmd struct {
	Index      int32
	StartValue int32
	EndValue   int32
}

func (c *SetDoutSyncCmd) Execute(t *Task) error {
	return t.motion.SetDoutSynched(c.Index, c.StartValue, c.EndValue)
}
func (c *SetDoutSyncCmd) Wait() WaitType { return WaitNone }
func (c *SetDoutSyncCmd) String() string {
	return fmt.Sprintf("SetDoutSync(%d=%d→%d)", c.Index, c.StartValue, c.EndValue)
}

// SetAoutCmd sets an analog output immediately.
type SetAoutCmd struct {
	Index int32
	Value float64
}

func (c *SetAoutCmd) Execute(t *Task) error { return t.motion.SetAout(c.Index, c.Value) }
func (c *SetAoutCmd) Wait() WaitType        { return WaitNone }
func (c *SetAoutCmd) String() string        { return fmt.Sprintf("SetAout(%d=%.2f)", c.Index, c.Value) }

// SetAoutSyncCmd sets an analog output synchronized with motion.
type SetAoutSyncCmd struct {
	Index      int32
	StartValue float64
	EndValue   float64
}

func (c *SetAoutSyncCmd) Execute(t *Task) error {
	return t.motion.SetAoutSynched(c.Index, c.StartValue, c.EndValue)
}
func (c *SetAoutSyncCmd) Wait() WaitType { return WaitNone }
func (c *SetAoutSyncCmd) String() string {
	return fmt.Sprintf("SetAoutSync(%d=%.2f→%.2f)", c.Index, c.StartValue, c.EndValue)
}

// SpindleSyncCmd sets spindle synchronization for subsequent moves.
type SpindleSyncCmd struct {
	Sync       float64
	MotionType int32
}

func (c *SpindleSyncCmd) Execute(t *Task) error {
	return t.motion.SetSpindlesync(c.Sync, c.MotionType)
}
func (c *SpindleSyncCmd) Wait() WaitType { return WaitNone }
func (c *SpindleSyncCmd) String() string { return fmt.Sprintf("SpindleSync(%.3f)", c.Sync) }
