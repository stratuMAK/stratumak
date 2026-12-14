// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package ngcpreview

// GenPreview contract tests against the real interpreter (librs274 at
// runtime, like internal/task). Pins the fixes from
// docs/dev/NGCPREVIEW_REVIEW_FINDINGS.md: N-1 (containment), N-2 (EXECUTE_FINISH is
// success), N-3 (INI accessor), N-4 (bounds), N-6/N-9 (partial segments +
// error line), N-11 (eval injection), plus the wire unit contract.

import (
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/internal/pathres"
	"github.com/stratuMAK/stratumak/src/stmak/pkg/inifile"
)

// newTestPreview builds an ngcPreview whose program allow-list is progDir,
// with no tooltable/persist services (both nil-tolerant).
func newTestPreview(t *testing.T, progDir string) *ngcPreview {
	t.Helper()
	pathres.SetDefaultForTest(t, progDir)
	return &ngcPreview{
		logger:      slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})),
		name:        "ngcpreview-test",
		linearUnits: 1.0,
		allowedDirs: []string{progDir},
		timeout:     30 * time.Second,
	}
}

func writeProg(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// Nothing trips in the preview, so #5061..#5069 must read the probe's target
// in the active work coordinates, as in LinuxCNC's gcodemodule -- not 0. A
// subroutine that moves relative to the probed point (vac-pod-pick: G53 G38.2,
// then G1 Z[#5063 + ...]) otherwise previews a move to about Z0 and trips the
// soft limits.
func TestGenPreviewProbeResultIsTheTarget(t *testing.T) {
	dir := t.TempDir()
	p := writeProg(t, dir, "probe.ngc",
		"g21\ng10 l2 p1 x10 z-100\ng54\ng53 g38.2 z-50 f50\n"+
			"g1 x[#5061 + 1] z[#5063 + 1]\nm2\n")
	m := newTestPreview(t, dir)
	res, err := m.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %q", res.Error)
	}
	if len(res.Segments) == 0 {
		t.Fatal("no segments")
	}
	// G53 Z-50 with G54 Z-100 is work Z50; X stays at machine 0, work X-10.
	// Segment ends are in inches.
	end := res.Segments[len(res.Segments)-1].End
	if gx, gz := end.X*25.4, end.Z*25.4; math.Abs(gx-(-9)) > 1e-6 || math.Abs(gz-51) > 1e-6 {
		t.Fatalf("move after probe ends at X%.4f Z%.4f (mm), want X-9 Z51", gx, gz)
	}
}

// N-2: EXECUTE_FINISH (tool change, probe, M66) is success-with-flag, not a
// stop condition — the preview must continue past it with no error.
func TestGenPreviewContinuesPastToolChangeAndProbe(t *testing.T) {
	dir := t.TempDir()
	// T0 M6 keeps the fixture independent of a tooltable service (T1 with an
	// empty table is a legitimate interp error); M6 sets toolchange_flag →
	// EXECUTE_FINISH either way, which is the N-2 path under test.
	p := writeProg(t, dir, "tc.ngc",
		"g21\nt0 m6\ng1 x10 f100\ng38.2 z-5 f50\ng1 x20\nm2\n")
	m := newTestPreview(t, dir)
	res, err := m.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("unexpected error: %q", res.Error)
	}
	var feeds, probes int
	for _, s := range res.Segments {
		switch s.Type {
		case 2:
			feeds++
		case 4:
			probes++
		}
	}
	if feeds < 2 || probes < 1 {
		t.Fatalf("preview truncated: %d feed segments (want >=2), %d probe (want >=1) of %d total",
			feeds, probes, len(res.Segments))
	}
	if len(res.ToolChanges) != 1 {
		t.Fatalf("tool changes recorded: %d, want 1", len(res.ToolChanges))
	}
}

// N-1: gen_preview must refuse a path outside the program allow-list, and
// the refusal must be BECAUSE of containment: the identical, parseable file
// inside the allowed dir succeeds (one-mutation rule).
func TestGenPreviewRefusesUncontainedPath(t *testing.T) {
	parent := t.TempDir()
	progDir := filepath.Join(parent, "programs")
	outside := filepath.Join(parent, "outside")
	for _, d := range []string{progDir, outside} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	const prog = "g21\ng1 x1 f100\nm2\n"
	escapee := writeProg(t, outside, "escape.ngc", prog)
	m := newTestPreview(t, progDir)

	res, err := m.GenPreview(escapee, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Error, "access denied") {
		t.Fatalf("uncontained path not refused for the right reason: error=%q segments=%d",
			res.Error, len(res.Segments))
	}
	if len(res.Segments) != 0 {
		t.Fatalf("refused preview still produced %d segments", len(res.Segments))
	}

	inside := writeProg(t, progDir, "inside.ngc", prog)
	res, err = m.GenPreview(inside, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" || len(res.Segments) == 0 {
		t.Fatalf("contained file should preview: error=%q segments=%d", res.Error, len(res.Segments))
	}
}

// N-6 (server half) + N-9: an interp error mid-file returns the partial
// segments AND the actual failing line number.
func TestGenPreviewErrorReturnsPartialSegmentsAndLine(t *testing.T) {
	dir := t.TempDir()
	p := writeProg(t, dir, "err.ngc",
		"g21\ng1 x1 f100\ng1 x2\ng1 x3\ng1 [garbage\nm2\n")
	m := newTestPreview(t, dir)
	res, err := m.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error == "" {
		t.Fatalf("expected an error for the garbage line")
	}
	var feeds int
	for _, s := range res.Segments {
		if s.Type == 2 {
			feeds++
		}
	}
	if feeds != 3 {
		t.Fatalf("partial geometry lost: %d feed segments, want 3 (error=%q)", feeds, res.Error)
	}
	if !strings.Contains(res.Error, "line 5") {
		t.Fatalf("error line wrong: %q (garbage is on line 5)", res.Error)
	}
}

// Wire contract: segment endpoints and arc centers are ALWAYS inches (AXIS
// internal units) — G21 mm input divided by 25.4, G20 passed through.
func TestGenPreviewWireUnitsInches(t *testing.T) {
	dir := t.TempDir()
	metric := writeProg(t, dir, "mm.ngc", "g21\ng0 x25.4 y0 z0\ng2 x25.4 i12.7 j0 f100\nm2\n")
	inch := writeProg(t, dir, "in.ngc", "g20\ng0 x1 y0 z0\ng2 x1 i0.5 j0 f100\nm2\n")
	m := newTestPreview(t, dir)

	rm, err := m.GenPreview(metric, "", "g21")
	if err != nil || rm.Error != "" {
		t.Fatalf("metric preview failed: %v %q", err, rm.Error)
	}
	ri, err := m.GenPreview(inch, "", "g20")
	if err != nil || ri.Error != "" {
		t.Fatalf("inch preview failed: %v %q", err, ri.Error)
	}
	if len(rm.Segments) != len(ri.Segments) {
		t.Fatalf("segment counts differ: %d vs %d", len(rm.Segments), len(ri.Segments))
	}
	for i := range rm.Segments {
		a, b := rm.Segments[i], ri.Segments[i]
		if !near(a.End.X, b.End.X) || !near(a.End.Y, b.End.Y) {
			t.Fatalf("segment %d endpoints differ: mm-prog (%f,%f) vs inch-prog (%f,%f)",
				i, a.End.X, a.End.Y, b.End.X, b.End.Y)
		}
		if a.Type == 3 && (!near(a.CenterX, b.CenterX) || !near(a.CenterY, b.CenterY)) {
			t.Fatalf("arc %d centers differ: (%f,%f) vs (%f,%f)", i, a.CenterX, a.CenterY, b.CenterX, b.CenterY)
		}
	}
}

// N-4: an endless loop WITH motion truncates at the segment cap; an endless
// loop WITHOUT motion hits the wall-clock bound. Both must return.
func TestGenPreviewBoundedOnEndlessProgram(t *testing.T) {
	dir := t.TempDir()
	m := newTestPreview(t, dir)
	m.segLimit = 500
	m.timeout = 3 * time.Second

	motion := writeProg(t, dir, "endless-motion.ngc",
		"g21\nf100\no100 while [1]\ng1 x0\ng1 x1\no100 endwhile\nm2\n")
	start := time.Now()
	res, err := m.GenPreview(motion, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Error, "truncated") {
		t.Fatalf("endless motion loop: want truncation error, got %q", res.Error)
	}
	if len(res.Segments) == 0 || len(res.Segments) > 500 {
		t.Fatalf("segment count outside cap: %d", len(res.Segments))
	}

	quiet := writeProg(t, dir, "endless-quiet.ngc",
		"g21\n#1=0\no100 while [1]\n#1=[#1+1]\no100 endwhile\nm2\n")
	res, err = m.GenPreview(quiet, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Error, "time limit") {
		t.Fatalf("endless quiet loop: want time-limit error, got %q", res.Error)
	}
	if elapsed := time.Since(start); elapsed > 30*time.Second {
		t.Fatalf("bounds did not bound: %s elapsed", elapsed)
	}
}

// N-3: with an INI accessor wired, Interp::init reads SUBROUTINE_PATH — an
// o<sub> call from there previews; without the INI it must fail. This is the
// one-mutation proof that the accessor is live.
func TestGenPreviewIniAccessorSubroutinePath(t *testing.T) {
	dir := t.TempDir()
	subDir := filepath.Join(dir, "subs")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProg(t, subDir, "mysub.ngc", "o<mysub> sub\ng1 x5 f100\no<mysub> endsub\nm2\n")
	p := writeProg(t, dir, "caller.ngc", "g21\nf100\no<mysub> call\nm2\n")

	ini, err := inifile.ParseString("[RS274NGC]\nSUBROUTINE_PATH = " + subDir + "\n")
	if err != nil {
		t.Fatal(err)
	}

	m := newTestPreview(t, dir)
	m.ini = ini
	res, err := m.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("with SUBROUTINE_PATH via accessor the call must preview; got %q", res.Error)
	}

	m2 := newTestPreview(t, dir)
	res, err = m2.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error == "" {
		t.Fatalf("without INI the o<mysub> call should fail — accessor test would be vacuous")
	}
}

// N-11: expressions that escape the #1=[...] bracket context are rejected.
func TestEvalExpressionRejectsInjection(t *testing.T) {
	m := newTestPreview(t, t.TempDir())
	for _, bad := range []string{"1] g0 x10", "1]", "1\ng0 x10", "1;comment"} {
		res, err := m.EvalExpression(bad)
		if err != nil {
			t.Fatal(err)
		}
		if res.Error == "" {
			t.Fatalf("injection %q not rejected", bad)
		}
	}
	res, err := m.EvalExpression("sin[30]*2 + [1+2]")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("legit expression rejected: %q", res.Error)
	}
	if !near(res.Value, 4.0) {
		t.Fatalf("sin[30]*2+[1+2] = %f, want 4.0", res.Value)
	}
}

func near(a, b float64) bool {
	d := a - b
	return d < 1e-6 && d > -1e-6
}

// A program that uses user-defined M-codes must still preview.
//
// convert_m rejects any M100-M199 whose interpreter slot is empty, and the
// shim left all hundred empty — so a machine whose workflow runs through
// M-code handlers (a coating cell calling M101 for every part) could not show
// a toolpath at all: the preview stopped at the first M-code with "unknown m
// code used". Preview must not EXECUTE them, but reading one is not executing
// it. #5399 reads 0, so a program that branches on the result takes the
// simulation path, which is what a preview should show.
func TestGenPreviewAcceptsUserDefinedMCodes(t *testing.T) {
	dir := t.TempDir()
	p := writeProg(t, dir, "mcode.ngc",
		"g21\nm102 p5.4\ng1 x10 f100\nm101\n#<r> = #5399\n"+
			"o101 if [#<r> GT 32]\n  g1 x99\no101 endif\n"+
			"g1 x20\nm102 p0\nm2\n")
	m := newTestPreview(t, dir)
	res, err := m.GenPreview(p, "", "g21")
	if err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatalf("preview refused a user-defined M-code: %q", res.Error)
	}
	var feeds int
	var maxX float64
	for _, s := range res.Segments {
		if s.Type == 2 {
			feeds++
			if s.End.X > maxX {
				maxX = s.End.X
			}
		}
	}
	if feeds < 2 {
		t.Fatalf("preview truncated at the M-code: %d feed segments, want >= 2", feeds)
	}
	// #5399 is 0 in preview, so the GT 32 branch must not have been taken.
	if maxX > 50 {
		t.Fatalf("preview took the branch guarded by #5399 (reached x%.0f); "+
			"the user-defined result should read 0", maxX)
	}
}
