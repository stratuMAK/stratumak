// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package comp

// The C names an fsm block generates, and the check that they do not
// collide with each other, with the component's declarations, or with what
// the generated file and C itself define.  A collision would otherwise only
// show up as a compiler error in the generated .c.

import (
	"fmt"
	"strings"

	"github.com/stratuMAK/stratumak/src/stmak/internal/modcompile/ast"
)

// hidden returns the prefix of f's hidden names.  __fsm_ is reserved for
// them.
func (f *fsmDecl) hidden() string { return "__fsm_" + f.Name }

// enumName returns the enum constant of a state.
func (f *fsmDecl) enumName(state string) string { return f.Name + "_" + state }

// helperName returns the per-state helper function of kind enter, exit,
// during or output.
func (f *fsmDecl) helperName(kind, state string) string {
	return fmt.Sprintf("%s_%s_%s", f.hidden(), kind, state)
}

// stateVarName returns the C expression holding the state: the state_var,
// or a hidden variable when there is none or it is an io pin.
func (f *fsmDecl) stateVarName() string {
	if f.StateVar != nil && !f.StateIO {
		return f.StateVar.String()
	}
	return f.hidden() + "_state"
}

// resetOutputsName returns the helper that writes the outputs to their
// defaults.
func (f *fsmDecl) resetOutputsName() string { return f.hidden() + "_reset_outputs" }

// actionTrans pairs a transition that has an action block with the state
// whose item it is (nil for an any item).
type actionTrans struct {
	From *fsmState
	T    *fsmTrans
}

// actions returns every transition with an action block, numbered by their
// index here: any items first, then the states in order.
func (f *fsmDecl) actions() []actionTrans {
	var out []actionTrans
	add := func(from *fsmState, t *fsmTrans) {
		if t != nil && t.Action != nil {
			out = append(out, actionTrans{from, t})
		}
	}
	for i := range f.AnyOn {
		add(nil, &f.AnyOn[i])
	}
	add(nil, f.AnyTimeout)
	for _, s := range f.States {
		for i := range s.On {
			add(s, &s.On[i])
		}
		if s.Timeout != nil {
			add(s, s.Timeout.Trans)
		}
	}
	return out
}

// actionName returns the helper function of the k-th action.
func (f *fsmDecl) actionName(k int) string { return fmt.Sprintf("%s_action_%d", f.hidden(), k) }

// genName is a generated identifier and what it is, for messages.
type genName struct {
	Name, What string
	Pos        ast.Pos
	// Tag is set for the enum tag, which lives in C's tag namespace: it
	// clashes with macros and declared names, not with the other names.
	Tag bool
}

// generatedNames lists every identifier the lowering defines for f.
func (f *fsmDecl) generatedNames() []genName {
	n := f.Name
	names := []genName{
		{n, "the call macro of fsm " + n, f.Pos, false},
		{n + "_in", "the state test macro of fsm " + n, f.Pos, false},
		{n + "_run", "the run function of fsm " + n, f.Pos, false},
		{n + "_state_name", "the state name function of fsm " + n, f.Pos, false},
		{n + "_reset_outputs", "the output reset macro of fsm " + n, f.Pos, false},
		{n + "_state", "the enum tag of fsm " + n, f.Pos, true},
		{f.hidden() + "_init", "a hidden variable of fsm " + n, f.Pos, false},
		{f.hidden() + "_enter", "a hidden variable of fsm " + n, f.Pos, false},
		{f.hidden() + "_timer", "a hidden variable of fsm " + n, f.Pos, false},
		{f.resetOutputsName(), "the output reset helper of fsm " + n, f.Pos, false},
	}
	if f.StateVar == nil || f.StateIO {
		names = append(names, genName{f.stateVarName(), "a hidden variable of fsm " + n, f.Pos, false})
	}
	for _, s := range f.States {
		names = append(names, genName{f.enumName(s.Name), fmt.Sprintf("the constant of state %s of fsm %s", s.Name, n), s.Pos, false})
		for _, h := range []struct {
			kind string
			blk  *cfrag
		}{{"enter", s.Enter}, {"exit", s.Exit}, {"during", s.During}, {"output", s.Output}} {
			if h.blk != nil {
				names = append(names, genName{f.helperName(h.kind, s.Name),
					fmt.Sprintf("the %s helper of state %s of fsm %s", h.kind, s.Name, n), s.Pos, false})
			}
		}
	}
	for k, a := range f.actions() {
		names = append(names, genName{f.actionName(k), "an action helper of fsm " + n, a.T.Pos, false})
	}
	return names
}

// shadowName is the hidden variable an output pin's shadow takes (fsm_lower.go):
// <hidden>_o_<pin>, with _<index> for a pin-array element.
func shadowName(hid string, d fsmDef) string {
	name := hid + "_o_" + d.Name
	if d.Kind == refPinElem {
		name = fmt.Sprintf("%s_%d", name, d.Index)
	}
	return name
}

// outputNames are the names the output shadows and their helpers take
// (fsm_lower.go): a shadow per output pin, the defaults, load and publish
// helpers, and an accessor per pin array with elements among the outputs.
// Registered with checkNames so that two outputs spelling the same shadow --
// arr(1) and arr_1 in one fsm, o_x of fsm m and x of fsm m_o -- are refused
// here, not by the C compiler as a duplicate member.
func (f *fsmDecl) outputNames(syms map[string]*sym) []genName {
	hid, n := f.hidden(), f.Name
	names := []genName{
		{hid + "_defaults", "the output defaults helper of fsm " + n, f.Pos, false},
		{hid + "_load", "the output load helper of fsm " + n, f.Pos, false},
		{hid + "_publish", "the output publish helper of fsm " + n, f.Pos, false},
	}
	arrays := map[string]bool{}
	for _, d := range f.Outputs {
		s := syms[d.Name]
		if s == nil || s.Kind != symPin {
			continue
		}
		names = append(names, genName{shadowName(hid, d),
			fmt.Sprintf("the shadow of output %s of fsm %s", d.fsmRef.String(), n), f.Pos, false})
		if d.Kind == refPinElem && !arrays[d.Name] {
			arrays[d.Name] = true
			names = append(names, genName{hid + "_oref_" + d.Name,
				fmt.Sprintf("the output accessor of pin array %s of fsm %s", d.Name, n), f.Pos, false})
		}
	}
	return names
}

// cKeywords are the C11/C23 keywords; a generated name may not be one.
var cKeywords = strings.Fields(`auto break case char const continue default do double else
	enum extern float for goto if inline int long register restrict return short signed
	sizeof static struct switch typedef union unsigned void volatile while
	_Alignas _Alignof _Atomic _Bool _Complex _Generic _Imaginary _Noreturn
	_Static_assert _Thread_local alignas alignof bool constexpr false nullptr
	static_assert thread_local true typeof typeof_unqual`)

// cgenNames are defined by every generated component, or by the headers it
// includes and user code commonly calls (math.h).  The FUNCTION bodies are
// added per component (funct_<name>, funct_<name>_body).
var cgenNames = strings.Fields(`inst_t inst_hal_t __comp_inst period fperiod personality data
	New cmod_t inst_init inst_start inst_stop inst_destroy userspace_thread
	FUNCTION FOR_ALL_INSTS EXTRA_SETUP EXTRA_CLEANUP extra_setup extra_cleanup
	MCODE MCODE_ABORTED MCODE_SLEEP user_mainloop TRUE FALSE rtapi_get_time
	STMAK_LOG STMAK_LOG_ERR STMAK_LOG_WARN STMAK_LOG_INFO STMAK_LOG_DBG
	STMAK_EXIT_FD STMAK_SHOULD_EXIT STMAK_NONBLOCKING
	acos asin atan atan2 ceil cos cosh exp fabs floor fmod frexp ldexp log log10
	modf pow sin sinh sqrt tan tanh fmin fmax round lround llround trunc rint
	lrint llrint copysign hypot cbrt exp2 log2 fma nan isnan isinf isfinite
	signbit fpclassify abs labs llabs NULL`)

// reservedPrefixes belong to the headers the generated file includes
// (hal_init, rtapi_print, stmak_logf, cmod_t, STMAK_NONBLOCKING,
// CMOD_ABI_VERSION, ...) and to its M-code bodies.
var reservedPrefixes = []string{"hal_", "rtapi_", "stmak_", "cmod_", "mcode_",
	"HAL_", "RTAPI_", "STMAK_", "CMOD_", "MCODE_"}

// checkNames rejects generated names that collide.
func (c *fsmChecker) checkNames(fsms []*fsmDecl) error {
	// taken: names nothing generated may use; gen, tags: names generated
	// so far in the ordinary and the tag namespace.
	taken := map[string]string{}
	for _, k := range cKeywords {
		taken[k] = "a C keyword"
	}
	for _, k := range cgenNames {
		taken[k] = "a name the generated code defines"
	}
	for _, fn := range c.comp.Functions {
		fc := "funct_" + ast.CName(fn.Name)
		taken[fc] = "the C function of function " + fn.Name
		taken[fc+"_body"] = "the C function of function " + fn.Name
	}
	for name, s := range c.syms {
		taken[name] = fmt.Sprintf("the C name of %s declared at %s", withArticle(s.describe()), s.Pos)
	}
	for _, mp := range c.comp.Modparams {
		taken[mp.Name] = fmt.Sprintf("modparam %s declared at %s", mp.Name, mp.Pos)
	}
	gen, tags := map[string]string{}, map[string]string{}
	for _, f := range fsms {
		if strings.HasPrefix(f.Name, "__") {
			return fmt.Errorf("%s: fsm %s: names starting with __ are reserved", f.Pos, f.Name)
		}
		for _, g := range append(f.generatedNames(), f.outputNames(c.syms)...) {
			for _, pfx := range reservedPrefixes {
				if strings.HasPrefix(g.Name, pfx) {
					return fmt.Errorf("%s: fsm %s: %s would be %s, but names starting with %s are reserved",
						g.Pos, f.Name, g.Name, g.What, pfx)
				}
			}
			own := gen
			if g.Tag {
				own = tags
			}
			prev, ok := taken[g.Name]
			if !ok {
				prev, ok = own[g.Name]
			}
			if ok {
				return fmt.Errorf("%s: fsm %s: %s would be %s, but it is already %s",
					g.Pos, f.Name, g.Name, g.What, prev)
			}
			own[g.Name] = g.What
		}
	}
	return nil
}

// withArticle prefixes s with "a" or "an".
func withArticle(s string) string {
	if s != "" && strings.ContainsRune("aeiouAEIOU", rune(s[0])) {
		return "an " + s
	}
	return "a " + s
}
