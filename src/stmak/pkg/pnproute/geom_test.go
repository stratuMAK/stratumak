// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package pnproute

import (
	"math"
	"strings"
	"testing"
)

// --------------------------------------------------------------------------
// Convexity validation (D7): the shape rule the whole package rests on
// --------------------------------------------------------------------------

func TestCheckConvex(t *testing.T) {
	tests := []struct {
		name    string
		poly    Polygon
		wantErr string // substring; "" = must be accepted
	}{
		{
			name: "rectangle ccw",
			poly: Polygon{{0, 0}, {100, 0}, {100, 50}, {0, 50}},
		},
		{
			name: "rectangle cw",
			poly: Polygon{{0, 50}, {100, 50}, {100, 0}, {0, 0}},
		},
		{
			name: "triangle",
			poly: Polygon{{0, 0}, {10, 0}, {5, 8}},
		},
		{
			name: "collinear vertices are fine",
			poly: Polygon{{0, 0}, {50, 0}, {100, 0}, {100, 50}, {0, 50}},
		},
		{
			name: "discretized circle",
			poly: discretizeCircle(Point{3, -7}, 12, 96),
		},
		{
			name:    "concave L",
			poly:    Polygon{{0, 0}, {100, 0}, {100, 100}, {50, 100}, {50, 50}, {0, 50}},
			wantErr: "not convex",
		},
		{
			name:    "self-intersecting star",
			poly:    star(5, 100, 100),
			wantErr: "self-intersecting",
		},
		{
			name:    "bowtie",
			poly:    Polygon{{0, 0}, {100, 100}, {100, 0}, {0, 100}},
			wantErr: "degenerate",
		},
		{
			name:    "repeated vertex",
			poly:    Polygon{{0, 0}, {100, 0}, {100, 0}, {100, 50}},
			wantErr: "repeats its neighbour",
		},
		{
			name:    "two vertices",
			poly:    Polygon{{0, 0}, {100, 0}},
			wantErr: "at least 3 vertices",
		},
		{
			name:    "all collinear",
			poly:    Polygon{{0, 0}, {50, 0}, {100, 0}},
			wantErr: "degenerate",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := checkConvex(tc.poly)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("checkConvex: unexpected error: %v", err)
			case tc.wantErr != "" && err == nil:
				t.Fatalf("checkConvex: want error containing %q, got nil", tc.wantErr)
			case tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr):
				t.Fatalf("checkConvex: want error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

// star returns a self-intersecting ring whose every turn has the same sign —
// the case the per-vertex convexity test alone cannot reject.
func star(points int, r1, r2 float64) Polygon {
	poly := make(Polygon, 0, points)
	for i := 0; i < points; i++ {
		// Skipping every other point of a regular polygon draws a pentagram.
		t := 2 * math.Pi * float64(i*2%points) / float64(points)
		poly = append(poly, Point{r1 * math.Cos(t), r2 * math.Sin(t)})
	}
	return poly
}

func TestDedupeRing(t *testing.T) {
	got := dedupeRing(Polygon{{0, 0}, {0, 0}, {10, 0}, {10, 10}, {10, 10}, {0, 0}})
	want := Polygon{{0, 0}, {10, 0}, {10, 10}}
	if len(got) != len(want) {
		t.Fatalf("dedupeRing: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("dedupeRing: got %v, want %v", got, want)
		}
	}
}

// --------------------------------------------------------------------------
// Offsetting: the safety margin the planner's correctness depends on
// --------------------------------------------------------------------------

func TestOffsetConvexOutKeepsUniformStandoff(t *testing.T) {
	const margin = 7.5
	for _, src := range []Polygon{
		{{0, 0}, {100, 0}, {100, 50}, {0, 50}},            // rectangle
		{{0, 0}, {60, 10}, {40, 70}},                      // skewed triangle
		{{0, 0}, {40, -20}, {90, 10}, {70, 60}, {10, 55}}, // irregular convex
	} {
		out := offsetConvexOut(src, margin, DefaultOffsetArcStep)
		if err := checkConvex(out); err != nil {
			t.Fatalf("offset of %v is not convex: %v", src, err)
		}
		// The corner arcs circumscribe the true offset, so every vertex sits
		// between margin and margin/cos(step/2) away from the source ring.
		maxStandoff := margin/math.Cos(DefaultOffsetArcStep/2) + 1e-9
		for _, p := range out {
			d := penetrationDepth(p, src)
			if pointInPolygon(p, src) {
				t.Fatalf("offset vertex %v fell inside the source polygon", p)
			}
			if d < margin-1e-9 || d > maxStandoff {
				t.Fatalf("offset vertex %v is %.6f from the source, want %.6f..%.6f",
					p, d, margin, maxStandoff)
			}
		}
		for _, p := range src {
			if !pointInPolygon(p, out) {
				t.Fatalf("source vertex %v is not inside the offset polygon", p)
			}
		}
		// The full margin survives between the vertices too — that is what the
		// circumscribed corner arcs buy, and what the clearance promise rests on.
		for i := range out {
			a, b := out[i], out[(i+1)%len(out)]
			mid := Point{(a.X + b.X) / 2, (a.Y + b.Y) / 2}
			if d := penetrationDepth(mid, src); d < margin-1e-9 {
				t.Fatalf("offset edge %d dips to %.6f from the source, want at least %.6f", i, d, margin)
			}
		}
	}
}

func TestErodeConvex(t *testing.T) {
	got := erodeConvex(Polygon{{0, 0}, {100, 0}, {100, 50}, {0, 50}}, 10)
	want := Polygon{{10, 10}, {90, 10}, {90, 40}, {10, 40}}
	if len(got) != len(want) {
		t.Fatalf("erodeConvex: got %d vertices, want %d", len(got), len(want))
	}
	for i := range want {
		if math.Abs(got[i].X-want[i].X) > 1e-9 || math.Abs(got[i].Y-want[i].Y) > 1e-9 {
			t.Fatalf("erodeConvex: vertex %d is %v, want %v", i, got[i], want[i])
		}
	}
}

// --------------------------------------------------------------------------
// Segment primitives
// --------------------------------------------------------------------------

func TestSegSegDistance(t *testing.T) {
	tests := []struct {
		name       string
		a, b, c, d Point
		want       float64
	}{
		{"parallel", Point{0, 0}, Point{10, 0}, Point{0, 5}, Point{10, 5}, 5},
		{"crossing", Point{0, 0}, Point{10, 10}, Point{0, 10}, Point{10, 0}, 0},
		{"touching endpoints", Point{0, 0}, Point{10, 0}, Point{10, 0}, Point{10, 10}, 0},
		{"apart, skew", Point{0, 0}, Point{10, 0}, Point{13, 4}, Point{20, 9}, 5},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := segSegDistance(tc.a, tc.b, tc.c, tc.d); math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("segSegDistance = %.9f, want %.9f", got, tc.want)
			}
		})
	}
}

func TestPointInPolygonEdgeCounts(t *testing.T) {
	sq := Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}}
	if !pointInPolygon(Point{5, 5}, sq) {
		t.Fatal("centre point reported outside")
	}
	if pointInPolygon(Point{15, 5}, sq) {
		t.Fatal("outside point reported inside")
	}
	// Just off the edge is decided reliably in both directions; a point exactly
	// on it is not, and no caller depends on that (see pointInPolygon).
	if pointInPolygon(Point{-1e-6, 5}, sq) {
		t.Fatal("point just outside the edge reported inside")
	}
	if !pointInPolygon(Point{1e-6, 5}, sq) {
		t.Fatal("point just inside the edge reported outside")
	}
}

func TestSegBlockedByPolygon(t *testing.T) {
	sq := Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}}
	core := erodeConvex(sq, DefaultCoreErode)
	tests := []struct {
		name    string
		a, b    Point
		blocked bool
	}{
		{"straight through", Point{-5, 5}, Point{15, 5}, true},
		{"clear of it", Point{-5, 15}, Point{15, 15}, false},
		{"along an edge", Point{0, -5}, Point{0, 15}, false},
		{"corner to corner", Point{0, 0}, Point{10, 10}, true},
		{"corner grazing", Point{-5, 5}, Point{5, -5}, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := segBlockedByPolygon(tc.a, tc.b, sq, core, DefaultSegmentSamples); got != tc.blocked {
				t.Fatalf("segBlockedByPolygon = %v, want %v", got, tc.blocked)
			}
		})
	}
}

// TestDiscretizeEllipsePartialArc guards the arc endpoint: a partial arc's
// ring must include the t=end vertex, or the closing chord starts one sample
// early and carves the last slice out of the dead zone (the unsafe direction).
func TestDiscretizeEllipsePartialArc(t *testing.T) {
	// Upper half of an ellipse with major radius 100 (along +X) and minor 50,
	// closed by the chord between (100,0) and (-100,0).
	poly := discretizeEllipse(Point{0, 0}, Point{100, 0}, 0.5, 0, math.Pi, 96)
	if got, want := len(poly), 97; got != want {
		t.Fatalf("partial arc has %d vertices, want %d (endpoint included)", got, want)
	}
	// A point inside the drawn zone just short of the arc end (t=pi).
	if p := (Point{-99.5, 0.5}); !pointInPolygon(p, poly) {
		t.Fatalf("interior point %v near the arc end is outside the discretized zone", p)
	}

	// A full ellipse still closes on itself without a duplicated seam vertex.
	full := discretizeEllipse(Point{0, 0}, Point{100, 0}, 0.5, 0, 2*math.Pi, 96)
	if got, want := len(full), 96; got != want {
		t.Fatalf("full ellipse has %d vertices, want %d", got, want)
	}
	if full[0].dist(full[len(full)-1]) < dupEps {
		t.Fatal("full ellipse repeats its seam vertex")
	}
}

func TestBoxOverlapsSegment(t *testing.T) {
	b := boundsOf(Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}})
	if b.overlapsSegment(Point{20, 20}, Point{30, 30}) {
		t.Fatal("segment far outside reported as overlapping")
	}
	if !b.overlapsSegment(Point{-5, 5}, Point{5, 5}) {
		t.Fatal("segment reaching into the box reported as not overlapping")
	}
	if got := b.gapToSegment(Point{20, 0}, Point{20, 10}); math.Abs(got-10) > 1e-9 {
		t.Fatalf("gapToSegment = %.6f, want 10", got)
	}
}

// ---------------------------------------------------------------------------
// PathTouches / Same: the scene gate's geometry (pnptask D45)
// ---------------------------------------------------------------------------

func TestPathTouches(t *testing.T) {
	// A 40x40 square with its left edge at x = 100.
	zone := Polygon{{100, 0}, {140, 0}, {140, 40}, {100, 40}}
	tests := []struct {
		name string
		path []Point
		want bool
	}{
		{"clear, beside it", []Point{{0, 0}, {90, 0}, {90, 40}}, false},
		{"clear, past a corner", []Point{{90, -10}, {150, -10}}, false},
		{"crosses it", []Point{{0, 20}, {200, 20}}, true},
		{"ends inside", []Point{{0, 20}, {120, 20}}, true},
		{"starts inside", []Point{{120, 20}, {0, 20}}, true},
		{"standing inside", []Point{{120, 20}}, true},
		{"standing outside", []Point{{0, 20}}, false},
		{"runs along an edge", []Point{{100, -10}, {100, 50}}, true},
		{"ends on an edge", []Point{{0, 20}, {100, 20}}, true},
		{"cuts a corner through vertices only", []Point{{90, -10}, {150, 50}}, true},
		{"empty path", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PathTouches(tt.path, zone); got != tt.want {
				t.Errorf("PathTouches = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestPolygonSame(t *testing.T) {
	sq := Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}}
	tests := []struct {
		name string
		q    Polygon
		want bool
	}{
		{"identical", Polygon{{0, 0}, {10, 0}, {10, 10}, {0, 10}}, true},
		{"other start vertex", Polygon{{10, 10}, {0, 10}, {0, 0}, {10, 0}}, true},
		{"other direction", Polygon{{0, 0}, {0, 10}, {10, 10}, {10, 0}}, true},
		{"within eps", Polygon{{0, 0}, {10, 0}, {10, 10.0000001}, {0, 10}}, true},
		{"one vertex moved", Polygon{{0, 0}, {10, 0}, {10, 12}, {0, 10}}, false},
		{"other vertex count", Polygon{{0, 0}, {10, 0}, {10, 10}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := sq.Same(tt.q, 1e-6); got != tt.want {
				t.Errorf("Same = %v, want %v", got, tt.want)
			}
		})
	}
}

// --------------------------------------------------------------------------
// ClipBox (D54): the axis limits laid over an outer limit
// --------------------------------------------------------------------------

func TestClipBox(t *testing.T) {
	rect := Polygon{{-732.5, -6}, {6, -6}, {6, 402.5}, {-732.5, 402.5}}

	// Inside the box: untouched.
	got, cut := rect.ClipBox(Point{-800, -10}, Point{10, 410})
	if cut || len(got) != 4 || got[0] != rect[0] {
		t.Fatalf("ring inside the box: got %v cut=%v, want it unchanged", got, cut)
	}

	// One side past the box: that side moves onto it, the rest stays.
	got, cut = rect.ClipBox(Point{-800, -5.2}, Point{10, 410})
	if !cut {
		t.Fatalf("Y min past the box: not reported as cut")
	}
	b := boundsOf(got)
	if b.minY != -5.2 || b.maxY != 402.5 || b.minX != -732.5 || b.maxX != 6 {
		t.Fatalf("Y min past the box: bounds %+v, want Y from -5.2, the rest as drawn", b)
	}
	if err := checkConvex(got); err != nil {
		t.Fatalf("clipped ring not convex: %v", err)
	}

	// A slanted ring: the cut lands on the box edge, the corner vertices
	// follow the slanted edges.
	diamond := Polygon{{0, -10}, {10, 0}, {0, 10}, {-10, 0}}
	got, cut = diamond.ClipBox(Point{-100, -5}, Point{100, 100})
	if !cut {
		t.Fatalf("diamond: not reported as cut")
	}
	want := map[Point]bool{{5, -5}: true, {10, 0}: true, {0, 10}: true, {-10, 0}: true, {-5, -5}: true}
	if len(got) != len(want) {
		t.Fatalf("diamond: got %v, want the 5 vertices %v", got, want)
	}
	for _, v := range got {
		if !want[v] {
			t.Fatalf("diamond: unexpected vertex %v in %v", v, got)
		}
	}
	if math.Abs(signedArea(got)-(200-25)) > 1e-9 {
		t.Fatalf("diamond: area %v, want 175", signedArea(got))
	}

	// Entirely outside: nothing left.
	if got, _ = rect.ClipBox(Point{100, 100}, Point{200, 200}); len(got) != 0 {
		t.Fatalf("ring outside the box: got %v, want empty", got)
	}
}
