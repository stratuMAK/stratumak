// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// License: GPL Version 2
package pnptask

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/pkg/pnproute"
)

// boundsOfPolygon returns the lower-left and upper-right corner of a polygon.
func boundsOfPolygon(p pnproute.Polygon) (min, max pnproute.Point) {
	min = pnproute.Point{X: math.Inf(1), Y: math.Inf(1)}
	max = pnproute.Point{X: math.Inf(-1), Y: math.Inf(-1)}
	for _, v := range p {
		min.X, min.Y = math.Min(min.X, v.X), math.Min(min.Y, v.Y)
		max.X, max.Y = math.Max(max.X, v.X), math.Max(max.Y, v.Y)
	}
	return min, max
}

func TestNewPlanners(t *testing.T) {
	setupPaths(t)
	cfg := mustLoad(t, trajSection+pnptaskSection+stationSections)

	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	// One planner per DEADZONE_FILE, in the order the deadzone-select pin
	// indexes them.
	if len(set.planners) != 2 || len(set.files) != 2 {
		t.Fatalf("planners/files = %d/%d, want 2/2", len(set.planners), len(set.files))
	}

	// The fixture limit is 600x500 and CLEARANCE is 10, so the usable region
	// is the limit eroded by 10 on every side.
	min, max := boundsOfPolygon(set.planners[0].Boundary())
	if math.Abs(min.X-10) > 1e-6 || math.Abs(min.Y-10) > 1e-6 ||
		math.Abs(max.X-590) > 1e-6 || math.Abs(max.Y-490) > 1e-6 {
		t.Errorf("eroded boundary = (%g,%g)..(%g,%g), want (10,10)..(590,490)", min.X, min.Y, max.X, max.Y)
	}

	// A planner that came out of this usable is one that can route between two
	// configured stations.
	route, err := set.planners[0].Plan(cfg.TrayDefs[0].SlotPos(0, 0), cfg.Procs[0].Pos)
	if err != nil {
		t.Fatalf("Plan between two configured stations: %v", err)
	}
	if len(route.Waypoints) < 2 {
		t.Errorf("route has %d points, want at least a start and a goal", len(route.Waypoints))
	}
}

// TestPlanWithinD13Budget: D13 lets a job's route planning add at most 100 ms
// to its cycle. Each plan between configured stations is judged by the CPU
// time it takes (cpuTime): a planner that is really too slow needs that CPU
// every time, while a shared, non-realtime runner only makes it wait for a
// CPU, which is not counted. The fastest of a few runs is taken, so a cold
// cache on the first is not the verdict. The race detector slows the code
// itself, so the budget is not judged under it. The plan-time pin reports a
// single wall-clock run and so cannot carry this verdict.
func TestPlanWithinD13Budget(t *testing.T) {
	if raceBuild {
		t.Skip("latency budget: not judged in a -race build")
	}
	const budget = 100 * time.Millisecond
	const runs = 5

	setupPaths(t)
	cfg := mustLoad(t, trajSection+pnptaskSection+stationSections)
	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}

	var stations []pnproute.Point
	for _, d := range cfg.TrayDefs {
		stations = append(stations, d.SlotPos(0, 0))
	}
	for _, p := range cfg.Procs {
		stations = append(stations, p.Pos)
	}

	for i, pl := range set.planners {
		for _, from := range stations {
			for _, to := range stations {
				if from == to {
					continue
				}
				fastest := time.Duration(math.MaxInt64)
				for r := 0; r < runs; r++ {
					var err error
					fastest = min(fastest, cpuTime(func() { _, err = pl.Plan(from, to) }))
					if err != nil {
						t.Fatalf("planner %d: Plan %v -> %v: %v", i, from, to, err)
					}
				}
				if fastest >= budget {
					t.Errorf("planner %d: Plan %v -> %v takes %v at best, over D13's %v",
						i, from, to, fastest, budget)
				}
			}
		}
	}
}

// TestHomeWarnings: a homed position the drawings cannot start a route from is
// named at load — a warning, not an error (a machine jogged clear before its
// first job is legitimate), so commissioning learns the cause instead of
// meeting a PLANNING_FAILED that only names coordinates.
func TestHomeWarnings(t *testing.T) {
	setupPaths(t)
	cfg := mustLoad(t, trajSection+pnptaskSection+stationSections)
	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}

	// The default home (0,0) sits at the fixture drawing's corner, inside the
	// eroded band: both drawings warn.
	if warns := set.homeWarnings(cfg); len(warns) != 2 {
		t.Errorf("home (0,0): %d warnings, want 2: %q", len(warns), warns)
	}

	// A home inside the usable region is silent.
	cfg.Home = pnproute.Point{X: 100, Y: 100}
	if warns := set.homeWarnings(cfg); len(warns) != 0 {
		t.Errorf("home (100,100): unexpected warnings %q", warns)
	}
}

// TestConfigReadsHomePosition: [JOINT_0]HOME/[JOINT_1]HOME feed Config.Home in
// machine units.
func TestConfigReadsHomePosition(t *testing.T) {
	setupPaths(t)
	cfg := mustLoad(t, trajSection+"[JOINT_0]\nHOME = 25\n[JOINT_1]\nHOME = 35\n"+pnptaskSection+stationSections)
	if cfg.Home.X != 25 || cfg.Home.Y != 35 {
		t.Errorf("Home = %+v, want (25, 35)", cfg.Home)
	}
}

// TestPlannersScaleToMM checks D23: the drawings are in machine units, so on an
// inch machine both the scene and the clearance have to be scaled to the
// internal mm — otherwise every station would sit far outside a 600 mm limit.
func TestPlannersScaleToMM(t *testing.T) {
	setupPaths(t)
	cfg := mustLoad(t, `
[KINS]
JOINTS = 3
[TRAJ]
COORDINATES = XYZ
LINEAR_UNITS = inch

[PNPTASK]
MOVE_HEIGHT = 1.0
CLEARANCE = 10.0
POS_TOLERANCE = 0.01
DEADZONE_FILE = zones_a.dxf

[PNPTASK_PROC_0]
ID = 20
X = 300.0
Y = 200.0
Z_PICK = 0.25
`)
	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	// 600 x 500 inch, eroded by a 10 inch clearance, all in mm.
	min, max := boundsOfPolygon(set.planners[0].Boundary())
	wantMin, wantMax := 10*25.4, 590*25.4
	if math.Abs(min.X-wantMin) > 1e-6 || math.Abs(max.X-wantMax) > 1e-6 {
		t.Errorf("eroded boundary X = %g..%g, want %g..%g", min.X, max.X, wantMin, wantMax)
	}
	if math.Abs(set.planners[0].Clearance()-254) > 1e-9 {
		t.Errorf("clearance = %g mm, want 254", set.planners[0].Clearance())
	}
	// The station is at 300 inch = 7620 mm, which is only inside the limit if
	// the scene was scaled with it.
	if err := set.planners[0].CheckPoint(cfg.Procs[0].Pos); err != nil {
		t.Errorf("configured station rejected after scaling: %v", err)
	}
}

// TestPlannersAllowStationBlockedInOneScene pins the "at least one scene" rule:
// a station a dead zone covers in one drawing but not in another is a legal
// machine — a fixture inside a sphere that has to open before the picker may
// enter it is exactly that. deadzone-select says which scene applies, every leg
// is planned against the scene of the moment, and a job into the station simply
// has to run while the scene that frees it is selected.
// TestMovableRegion: D45's region is the zones not drawn identically in every
// drawing. Two copies of the same drawing: nothing moves. One drawing with the
// zone and one without: that zone, and a path's contact with it is what
// touchesMovable answers.
func TestMovableRegion(t *testing.T) {
	setupPaths(t) // zones.dxf twice
	set, err := newPlanners(mustLoad(t, trajSection+pnptaskSection+stationSections))
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	if len(set.movable) != 0 {
		t.Errorf("identical drawings: movable region = %v, want empty", set.movable)
	}

	setupPathsWith(t, map[string]string{zonesA: fixtureOpen, zonesB: fixtureClear})
	set, err = newPlanners(mustLoad(t, trajSection+pnptaskSection+stationSections))
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	if len(set.movable) != 1 {
		t.Fatalf("one drawing with the zone, one without: %d movable polygons, want 1", len(set.movable))
	}
	// zones.dxf's zone is (450,50)..(550,150).
	through := []pnproute.Point{{X: 100, Y: 100}, {X: 580, Y: 100}}
	around := []pnproute.Point{{X: 100, Y: 100}, {X: 400, Y: 200}, {X: 580, Y: 200}}
	if !set.touchesMovable(through) {
		t.Error("a path straight through the zone does not touch the region")
	}
	if set.touchesMovable(around) {
		t.Error("a path around the zone touches the region")
	}
	if !set.touchesMovable([]pnproute.Point{{X: 500, Y: 100}}) {
		t.Error("a head standing inside the zone does not touch the region")
	}
}

func TestPlannersAllowStationBlockedInOneScene(t *testing.T) {
	// zones_b puts a dead zone over proc station 20; zones_a leaves it clear.
	setupPathsWith(t, map[string]string{zonesA: fixtureClear, zonesB: fixtureBlock})
	cfg := mustLoad(t, trajSection+pnptaskSection+stationSections)
	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	// The two scenes have to actually disagree about it, or the case proves
	// nothing: free in file 0, blocked in file 1.
	pos := cfg.Procs[0].Pos
	if err := set.planners[0].CheckPoint(pos); err != nil {
		t.Errorf("station rejected by the clear drawing: %v", err)
	}
	if err := set.planners[1].CheckPoint(pos); err == nil {
		t.Error("the blocked drawing accepted the station; the fixture no longer covers it")
	}
}

// threeDrawingSection is pnptaskSection with a third dead-zone drawing, for the
// cases that need a station usable in one scene and blocked in two others.
const threeDrawingSection = pnptaskSection + `DEADZONE_FILE = zones_c.dxf
`

func TestPlannersRejectBadPositions(t *testing.T) {
	// Blocked in *every* configured drawing: the one case where a station
	// inside a dead zone is still a configuration error, because no selector
	// value can ever free it.
	blockedEverywhere := func(t *testing.T) {
		t.Helper()
		setupPathsWith(t, map[string]string{zonesA: fixtureBlock, zonesB: fixtureBlock})
	}
	clearZones := func(t *testing.T) {
		t.Helper()
		setupPaths(t)
	}

	cases := []struct {
		name    string
		setup   func(*testing.T)
		ini     string
		want    string
		wantErr error
	}{{
		name:    "proc station inside a dead zone in every drawing",
		setup:   blockedEverywhere,
		ini:     trajSection + pnptaskSection + stationSections,
		want:    "[PNPTASK_PROC_0]X/Y",
		wantErr: pnproute.ErrInDeadzone,
	}, {
		name:  "proc station outside the limit",
		setup: clearZones,
		ini: trajSection + pnptaskSection + `
[PNPTASK_PROC_0]
ID = 20
X = 700.0
Y = 200.0
Z_PICK = 5.0
`,
		want:    "[PNPTASK_PROC_0]X/Y",
		wantErr: pnproute.ErrOutsideLimit,
	}, {
		name:  "wait position inside a dead zone",
		setup: clearZones,
		ini: trajSection + pnptaskSection + `
[PNPTASK_PROC_0]
ID = 20
X = 300.0
Y = 200.0
Z_PICK = 5.0
WAIT_X = 500.0
WAIT_Y = 100.0
`,
		want:    "[PNPTASK_PROC_0]WAIT_X/WAIT_Y",
		wantErr: pnproute.ErrInDeadzone,
	}, {
		// A dead zone in the middle of a tray's footprint touches no corner,
		// which is why every slot is checked and not just the extremes.
		name:  "interior tray slot inside a dead zone",
		setup: clearZones,
		ini: trajSection + pnptaskSection + `
[PNPTASK_TRAYDEF_0]
ID = 1
ROWS = 1
COLS = 5
FIRST_X = 300.0
FIRST_Y = 100.0
LAST_X = 500.0
LAST_Y = 100.0
COL_STEP = 50.0

[PNPTASK_TRAY_0]
ID = 10
Z_PICK = 2.5
`,
		want:    "[PNPTASK_TRAYDEF_0] slot (col 3, row 0)",
		wantErr: pnproute.ErrInDeadzone,
	}, {
		name:  "single-position tray outside the limit",
		setup: clearZones,
		ini: trajSection + pnptaskSection + `
[PNPTASK_TRAYDEF_0]
ID = 1
FIRST_X = 5.0
FIRST_Y = 5.0

[PNPTASK_TRAY_0]
ID = 10
Z_PICK = 2.5
`,
		want:    "[PNPTASK_TRAYDEF_0]FIRST_X/FIRST_Y",
		wantErr: pnproute.ErrOutsideLimit,
	}}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup(t)
			cfg := mustLoad(t, tc.ini)
			_, err := newPlanners(cfg)
			if err == nil {
				t.Fatalf("newPlanners succeeded, want an error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to name %s", err, tc.want)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("error = %v, want it to wrap %v", err, tc.wantErr)
			}
			// The message has to say that no drawing accepts the position and
			// name one that rejected it: "it is in a dead zone" alone leaves
			// the operator to guess whether some other scene would have freed
			// it, and which drawing to go and look at.
			if !strings.Contains(err.Error(), "usable in none of") {
				t.Errorf("error = %v, want it to say the position is usable in no drawing", err)
			}
			if !strings.Contains(err.Error(), zonesA) {
				t.Errorf("error = %v, want it to name the drawing that rejected it", err)
			}
		})
	}
}

// TestPlannersRejectBadDrawing covers the load-time failure of the drawing
// itself: pnproute refuses geometry it cannot plan around, and that has to fail
// the module load rather than surface at the first job.
func TestPlannersRejectBadDrawing(t *testing.T) {
	dir := setupPaths(t)
	empty := "0\nSECTION\n2\nENTITIES\n0\nENDSEC\n0\nEOF\n"
	if err := os.WriteFile(filepath.Join(dir, zonesA), []byte(empty), 0o644); err != nil {
		t.Fatalf("overwriting fixture: %v", err)
	}
	cfg := mustLoad(t, trajSection+pnptaskSection+stationSections)
	_, err := newPlanners(cfg)
	if err == nil {
		t.Fatal("newPlanners accepted a drawing with no outer limit")
	}
	if !strings.Contains(err.Error(), "dead-zone file 0") {
		t.Errorf("error = %v, want it to name the offending file", err)
	}
}

// TestPlannersClipToAxisLimits: D54. The axis position limits are laid over
// every drawing's outer limit, so the usable region ends at an axis limit
// wherever the drawing (eroded by CLEARANCE) reached past it, and the load
// says so. A drawing inside the axis limits is left alone and silent.
func TestPlannersClipToAxisLimits(t *testing.T) {
	setupPaths(t)

	// The fixture limit eroded by CLEARANCE 10 is (10,10)..(590,490). X max
	// 580 cuts it, Y min 0 does not, the others are unbounded.
	cfg := mustLoad(t, trajSection+"[AXIS_X]\nMAX_LIMIT = 580\n[AXIS_Y]\nMIN_LIMIT = 0\n"+
		pnptaskSection+stationSections)
	set, err := newPlanners(cfg)
	if err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	for i, pl := range set.planners {
		min, max := boundsOfPolygon(pl.Boundary())
		if math.Abs(min.X-10) > 1e-9 || math.Abs(min.Y-10) > 1e-9 ||
			math.Abs(max.X-580) > 1e-6 || math.Abs(max.Y-490) > 1e-9 {
			t.Errorf("drawing %d: usable region (%g,%g)..(%g,%g), want (10,10)..(580,490)",
				i, min.X, min.Y, max.X, max.Y)
		}
		// The head may stand on the limit: a route starts there.
		if err := pl.CheckPoint(pnproute.Point{X: 580, Y: 200}); err != nil {
			t.Errorf("drawing %d: a point on the X max limit: %v", i, err)
		}
		if err := pl.CheckPoint(pnproute.Point{X: 580.01, Y: 200}); !errors.Is(err, pnproute.ErrOutsideLimit) {
			t.Errorf("drawing %d: a point past the X max limit: %v, want ErrOutsideLimit", i, err)
		}
	}
	if len(set.warnings) != 2 {
		t.Fatalf("warnings = %q, want one per drawing", set.warnings)
	}
	for _, w := range set.warnings {
		if !strings.Contains(w, "X max 590.000 (after CLEARANCE) against [AXIS_X]MAX_LIMIT 580.000") ||
			strings.Contains(w, "Y min") {
			t.Errorf("warning %q: want the X max side named, and only it", w)
		}
	}

	// A limit exactly on a corner of the usable region, the head homed there
	// (the axis range's corner): the route still starts.
	cfg = mustLoad(t, trajSection+"[AXIS_X]\nMIN_LIMIT = 20\n[AXIS_Y]\nMIN_LIMIT = 20\n"+
		pnptaskSection+stationSections)
	if set, err = newPlanners(cfg); err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	if _, err := set.planners[0].Plan(pnproute.Point{X: 20, Y: 20}, cfg.Procs[0].Pos); err != nil {
		t.Errorf("route from the axis range's corner: %v", err)
	}

	// No axis limits, or limits wider than the drawing: nothing to say.
	cfg = mustLoad(t, trajSection+"[AXIS_X]\nMIN_LIMIT = -5\nMAX_LIMIT = 600\n"+
		pnptaskSection+stationSections)
	if set, err = newPlanners(cfg); err != nil {
		t.Fatalf("newPlanners: %v", err)
	}
	if len(set.warnings) != 0 {
		t.Errorf("drawing inside the axis limits: unexpected warnings %q", set.warnings)
	}
}
