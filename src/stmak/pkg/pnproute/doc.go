// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
/*
Package pnproute plans collision-free XY travel for the pick-and-place task.

A [Scene] is the world the machine moves in: one closed outer limit and a set of
dead zones the head must not enter, both read from a DXF drawing. A [Planner]
binds a scene to one clearance (safety margin) and answers shortest-route
queries between two points:

	scene, err := pnproute.LoadDXFFile("zones.dxf")
	pl, err := pnproute.NewPlanner(scene, 10.0)   // once, at startup
	route, err := pl.Plan(from, to)               // per job leg

# Method

Dead zones are grown and the outer limit shrunk by the clearance using a true
Minkowski offset: every edge moves by the clearance along its normal and every
convex corner is rounded with an arc of that radius. The shortest path around
the offset shapes — straight tangents plus corner arcs of radius = clearance —
is the route. Safety margin and corner rounding are therefore the same
operation: a larger clearance also buys gentler (faster) corners.

The route is a polyline; smoothing and timing are left to the trajectory
planner, which blends corners *inward*, toward the dead zone. Choose the
clearance as `true safety margin + blend tolerance` so the blended path still
clears the zone. The planner routes a single reference point (the machine
position); the drawn zones must be valid for that point — the natural way to
get that is to teach them in machine coordinates, driving the machine along
the relevant edges, so the outlines embody the physical extent of whatever
the machine carries.

# Smooth paths

The route decides which side of each dead zone a leg passes; [Planner.Smooth]
shapes it into a smooth curve through its corner points (a natural cubic
spline or a centripetal Catmull-Rom curve), pushing keys out where the curve
falls short of the clearance. A curve is commanded as a chain of tangent arcs
([Segment], two arcs per piece of about [ArcPieceLength] mm, ending in a
[ArcEndLine] straight line), and the clearance is checked on that chain, the
geometry actually driven, measured to the zones as drawn. [Planner.PlanPath]
plans and shapes a leg in one call: of the route and the two curves it drives
the one a model of the trajectory planner says is fastest, and gives the
curve's segments their requested speeds.
Where no curve comes clear, the route itself is driven: it is clear by
construction, so a curve may improve a leg, never make it impossible.

# Cost split

[NewPlanner] does the expensive work once: offsetting the shapes, discarding
nodes that no route can use, and building the full visibility graph over the
remaining static nodes. [Planner.Plan] only inserts the two query points — one
segment test per static node — and runs Dijkstra over the cached adjacency, so
per-job planning stays far below the pick-and-place cycle's latency budget.

A Planner is immutable once built and safe for concurrent use.

# Geometry rules

Both the outer limit and every dead-zone loop must be closed and *convex*;
concave input is rejected at load time with a descriptive error. A loop is a
closed polyline (LWPOLYLINE/POLYLINE, no bulge segments) or a chain of separate
LINE and ARC entities that meet end to end — the way CAD users draw an outline
with fillets. Segments are chained by endpoint coincidence, in any order and
direction; a chain that does not close, or a point where three or more segments
meet, is an error naming the coordinates. Circles and ellipses are convex by
construction and are discretized on load, as are the arcs of a chain. Dead
zones may overlap: shortest paths only ever bend at convex corners, so the
vertices of the individual offset shapes still carry every corner the route
can use.

Everything curved is approximated by polygons, and always in the conservative
direction: a discretized circle contains the drawn one, and the polygonal corner
arcs of the offset lie outside the true offset. The margin a route achieves is
therefore never smaller than the clearance asked for — it is a few tenths of a
percent larger, which [WithArcSegments] and [WithOffsetArcStep] trade against
graph size and planning time.

# Not in scope (v1)

  - Concave dead zones — decompose them into convex parts, or draw their convex
    hull.
  - Dead zones that appear, move or vanish at runtime. A Planner is built from a
    fixed scene; a changed world means a new Planner.
  - SPLINE entities and bulge (arc) segments inside a polyline. Draw the
    outline as a closed polyline of straight segments, or as LINE and ARC
    entities that meet end to end.
*/
package pnproute
