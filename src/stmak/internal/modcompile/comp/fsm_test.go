// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package comp

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/stratuMAK/stratumak/src/stmak/internal/modcompile/ast"
)

// fsmHeader is the declaration part shared by the fsm tests: every name the
// design document's example refers to.
const fsmHeader = `component t "fsm test";
pin in bit in1;
pin in bit in2;
pin in bit estop;
pin in bit ack;
pin in bit reset_fsm;
pin in bit enable_fsm;
pin out bit out1;
pin out bit out2;
pin out bit out3;
pin out bit special_timeout;
pin out s32 fsm_state;
pin out float fsm_timer;
param rw float wait_s = 1;
variable int latched1;
variable int latched2;
function _;
`

// designExample is the example from MODCOMPILE_FSM_DESIGN.md.
const designExample = `fsm test_fsm {
    inputs:    in1, in2, estop, ack;
    outputs:   out1, out2, out3 = 1, special_timeout;
    latched:   latched1, latched2 = 3;
    reset:     (reset_fsm);
    enable:    (enable_fsm);
    state_var: fsm_state;
    timer_var: fsm_timer;
    initial:   IDLE;

    any {
        on (estop) -> FAULT;
        timeout -> TIMEOUT;
    }

    state IDLE {
        on_enter { out1 = 1; }
        on_exit  { out2 = 1; latched1 = 1; }
        on (in1 || in2 == 1) -> WAIT_RELEASE;
        timeout (60s) -> TIMEOUT { special_timeout = 1; }
    }

    state WAIT_RELEASE {
        output { out3 = 0; }
        during { latched2++; }
        on (!in1) -> IDLE;
        timeout (wait_s);           /* handled by any { timeout -> ... } */
    }

    state TIMEOUT {
        on (ack) -> IDLE;
    }

    state FAULT {
        on (!estop && ack) -> IDLE;
    }
};
`

const fsmCall = "\n;;\ntest_fsm();\n"

func parseFSMSrc(t *testing.T, src string) *ast.Package {
	t.Helper()
	pkg, err := Parse("t.comp", src)
	if err != nil {
		t.Fatalf("Parse error: %v", err)
	}
	return pkg
}

func TestParseFSMInternalOn(t *testing.T) {
	pkg := parseFSMSrc(t, fsmHeader+`fsm m { inputs: in1, in2; latched: latched1;
state A { on (in1) { latched1++; } on (in2) -> B; timeout (1) -> B; } state B { on (!in2) -> A; } };
;;
m();
`)
	got := pkg.Component.FSMs[0].States[0].Transitions
	want := []ast.FSMTransition{
		{Cond: "in1", Action: true, Internal: true},
		{Cond: "in2", Target: "B"},
		{Timeout: true, Cond: "1", Target: "B"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("transitions %+v, want %+v", got, want)
	}
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings %q", pkg.Warnings)
	}
}

func TestParseFSMInternalTimeout(t *testing.T) {
	pkg := parseFSMSrc(t, fsmHeader+`fsm m { inputs: in1; latched: latched1;
state A { on (in1) -> B; timeout (2) { latched1++; } } state B { on (!in1) -> A; } };
;;
m();
`)
	got := pkg.Component.FSMs[0].States[0].Transitions
	want := []ast.FSMTransition{
		{Cond: "in1", Target: "B"},
		{Timeout: true, Cond: "2", Action: true, Internal: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("transitions %+v, want %+v", got, want)
	}
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings %q", pkg.Warnings)
	}
}

func TestParseFSMDesignExample(t *testing.T) {
	pkg := parseFSMSrc(t, fsmHeader+designExample+fsmCall)
	if len(pkg.Component.FSMs) != 1 {
		t.Fatalf("got %d FSMs, want 1", len(pkg.Component.FSMs))
	}
	f := pkg.Component.FSMs[0]
	f.Pos = ast.Pos{}
	want := ast.FSM{
		Name:     "test_fsm",
		Initial:  "IDLE",
		Inputs:   []string{"in1", "in2", "estop", "ack"},
		Outputs:  []string{"out1", "out2", "out3 = 1", "special_timeout"},
		Latched:  []string{"latched1", "latched2 = 3"},
		Reset:    "reset_fsm",
		Enable:   "enable_fsm",
		StateVar: "fsm_state",
		TimerVar: "fsm_timer",
		Any: []ast.FSMTransition{
			{Cond: "estop", Target: "FAULT"},
			{Timeout: true, Target: "TIMEOUT"},
		},
		States: []ast.FSMState{
			{Name: "IDLE", Number: 0, OnEnter: true, OnExit: true, Transitions: []ast.FSMTransition{
				{Cond: "in1 || in2 == 1", Target: "WAIT_RELEASE"},
				{Timeout: true, Cond: "60s", Target: "TIMEOUT", Action: true},
			}},
			{Name: "WAIT_RELEASE", Number: 1, During: true, Output: true, Transitions: []ast.FSMTransition{
				{Cond: "!in1", Target: "IDLE"},
				{Timeout: true, Cond: "wait_s"},
			}},
			{Name: "TIMEOUT", Number: 2, Transitions: []ast.FSMTransition{
				{Cond: "ack", Target: "IDLE"},
			}},
			{Name: "FAULT", Number: 3, Transitions: []ast.FSMTransition{
				{Cond: "!estop && ack", Target: "IDLE"},
			}},
		},
	}
	if !reflect.DeepEqual(f, want) {
		t.Errorf("FSM description:\n got %+v\nwant %+v", f, want)
	}
}

// The header after an fsm block must be tokenised as before: HAL names with
// '-' and '.' still scan as one identifier.
func TestParseFSMRestoresHeaderScanning(t *testing.T) {
	src := fsmHeader + `fsm m { state A { on (in1) -> A; } };
pin out bit my-pin.x;
` + "\n;;\nm();\n"
	pkg := parseFSMSrc(t, src)
	last := pkg.Component.Pins[len(pkg.Component.Pins)-1]
	if last.Name != "my-pin.x" {
		t.Errorf("pin after fsm block parsed as %q", last.Name)
	}
}

func TestParseFSMCaptures(t *testing.T) {
	src := fsmHeader + `fsm m {
    outputs: out1 = fmin(wait_s, 2), out2 = (a ? b : c);
    state A {
        on (strchr("),;}", ')') != 0 /* ) */) -> B { /* } */ out1 = 1; // }
        }
    }
    state B { on(in1)->A; timeout(1)->A; }
};` + fsmCall
	pkg := parseFSMSrc(t, src)
	f := pkg.Component.FSMs[0]
	if got := f.Outputs; !reflect.DeepEqual(got, []string{"out1 = fmin(wait_s, 2)", "out2 = (a ? b : c)"}) {
		t.Errorf("outputs = %q", got)
	}
	if got := f.States[0].Transitions[0].Cond; got != `strchr("),;}", ')') != 0 /* ) */` {
		t.Errorf("condition = %q", got)
	}
	if got := f.States[1].Transitions; len(got) != 2 || got[0].Target != "A" || got[1].Target != "A" {
		t.Errorf("unspaced transitions = %+v", got)
	}
}

func TestParseFSMArrayRefs(t *testing.T) {
	src := `component t "x";
pin in bit in_arr#[4];
pin out bit out_arr#[4];
variable int buf[3];
function _;
fsm m {
    inputs: in_arr(1), buf[2];
    outputs: out_arr(0) = 1;
    state A { on (in_arr(1)) -> A; }
};` + "\n;;\nm();\n"
	pkg := parseFSMSrc(t, src)
	f := pkg.Component.FSMs[0]
	if !reflect.DeepEqual(f.Inputs, []string{"in_arr(1)", "buf[2]"}) || !reflect.DeepEqual(f.Outputs, []string{"out_arr(0) = 1"}) {
		t.Errorf("inputs %q outputs %q", f.Inputs, f.Outputs)
	}
}

func TestParseFSMErrors(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"no states", `fsm m { inputs: in1; };`, "has no states"},
		{"dup state", `fsm m { state A { } state A { } };`, "duplicate state A"},
		{"dup item", `fsm m { inputs: in1; inputs: in2; state A { } };`, "duplicate inputs"},
		{"dup any", `fsm m { any { } any { } state A { } };`, "more than one any block"},
		{"dup any timeout", `fsm m { any { timeout -> A; timeout -> A; } state A { } };`, "more than one timeout in any"},
		{"dup during", `fsm m { state A { during { } during { } } };`, "duplicate during"},
		{"dup timeout", `fsm m { state A { timeout (1); timeout (2); } };`, "duplicate timeout"},
		{"internal on in any", `fsm m { any { on (x) { y = 1; } } state A { } };`, "an on without a target is allowed in states only"},
		{"on without target or action", `fsm m { state A { on (x); } };`, "on without a target needs an action"},
		{"unknown item", `fsm m { output: out1; state A { } };`, `unknown item "output"`},
		{"unknown state item", `fsm m { state A { on_entry { } } };`, `unknown item "on_entry"`},
		{"missing semi", `fsm m { state A { } }`, "expected ';' after '}'"},
		{"computed index", `fsm m { inputs: in1(i); state A { } };`, "integer literal"},
		{"unbalanced", `fsm m { state A { on (a]) -> A; } };`, "unbalanced"},
		{"empty cond", `fsm m { state A { on ( ) -> A; } };`, "empty expression"},
		{"empty default", `fsm m { outputs: out1 = ; state A { } };`, "empty default"},
		{"unterminated", `fsm m { state A { on ("x) -> A; } };`, "unterminated string"},
		{"any item", `fsm m { any { during { } } state A { } };`, "expected 'on' or 'timeout'"},
		{"names the fsm", `fsm m { outputs: out1 = ; state A { } };`, "fsm m: empty default"},
		{"comment-only cond", `fsm m { state A { on (/* x */) -> A; } };`, "empty expression"},
		{"comment-only default", `fsm m { outputs: out1 = /* x */ ; state A { } };`, "empty default for out1"},
		{"unclosed paren", `fsm m { state A { on (in1 && (in2) -> A; } };`,
			`t.comp:18:40: fsm m: unexpected ';': "(" opened at t.comp:18:22 is not closed`},
		{"unclosed in block", `fsm m { state A { on_enter { f(1; } } };`,
			`t.comp:18:35: fsm m: unbalanced "}": "(" opened at t.comp:18:31 is not closed`},
		{"block closes paren", `fsm m { state A { on (in1 } } };`,
			`unbalanced "}": "(" opened at t.comp:18:22 is not closed`},
		{"comment continues", "fsm m { state A { on (in1 // note \\\n && in2) -> A; } };",
			"'//' comment ends in a backslash"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.comp", fsmHeader+tc.body+fsmCall)
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestCaptureCPosition(t *testing.T) {
	sc := NewScanner("f", "a = \n  f(1, 2) , y;")
	sc.Next() // a
	sc.Next() // =
	c, err := sc.CaptureC(",;", ast.Pos{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Text != " \n  f(1, 2) " || c.Pos.Line != 1 || c.Pos.Col != 4 || c.Indent != "   " {
		t.Errorf("got %+v", c)
	}
	sc = NewScanner("f", "\tx (y);")
	sc.Next() // x
	sc.Next() // (
	if c, _ = sc.CaptureC(")", ast.Pos{}); c.Indent != "\t   " {
		t.Errorf("indent %q, want tab kept", c.Indent)
	}
	sc = NewScanner("f", "\"\u00e4\" x (y);")
	sc.Next() // "ä"
	sc.Next() // x
	sc.Next() // (
	if c, _ = sc.CaptureC(")", ast.Pos{}); c.Indent != "        " {
		t.Errorf("indent %q, want one blank per byte", c.Indent)
	}
}

func TestFSMDesignExampleClean(t *testing.T) {
	pkg := parseFSMSrc(t, fsmHeader+designExample+fsmCall)
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings:\n%s", strings.Join(pkg.Warnings, "\n"))
	}
}

// checkHeader adds declarations of every kind the list rules distinguish.
const checkHeader = fsmHeader + `pin io bit iob;
pin out u32 ustate;
pin out bit outc if personality & 1;
pin out bit outa#[2 : personality];
pin in bit ina#[3];
pin out bit outs#[3];
param rw s32 prm;
variable double dvar;
variable float fvar;
variable int ivar;
variable int iarr[2];
variable double *dptr;
`

func TestFSMCheckErrors(t *testing.T) {
	cases := []struct {
		name, body, want string
	}{
		{"unknown name", `fsm m { inputs: nope; state A { } };`, "nope is not a declared pin or variable"},
		{"param listed", `fsm m { inputs: prm; state A { } };`, "prm is a param"},
		{"in pin as output", `fsm m { outputs: in1; state A { } };`, "outputs: in1 is an in pin"},
		{"in pin latched", `fsm m { latched: in1; state A { } };`, "latched: in1 is an in pin"},
		{"in pin persistent", `fsm m { persistent: in1; state A { } };`, "persistent: in1 is an in pin"},
		{"latched and persistent", `fsm m { latched: out1; persistent: out1; state A { } };`,
			"more than one of outputs, latched, persistent"},
		{"during reads output", `fsm m { outputs: out1; latched: ivar; state A { during { ivar = out1; } } };`,
			"fsm m: state A: during reads output out1, which always holds its default here"},
		{"during reads output elem", `fsm m { outputs: outs(0), outs(1), outs(2); latched: ivar; state A { during { ivar = outs(i); } } };`,
			"state A: during reads outs(...), and every element of outs is an output"},
		{"during writes output", `fsm m { outputs: out1; state A { during { out1 = 1; } } };`,
			"state A: during writes out1, an output of this fsm; during runs before the transitions"},
		{"during writes output element", `fsm m { outputs: outs(1); state A { during { outs(1) |= 1; } } };`,
			"during writes outs(1), an output of this fsm"},
		{"output writes persistent", `fsm m { persistent: out1; state A { output { out1 = 1; } } };`,
			"output writes out1, which is not an output of this fsm"},
		{"conditional pin", `fsm m { outputs: outc; state A { } };`, "may not exist"},
		{"personality array", `fsm m { outputs: outa(0); state A { } };`, "may not exist"},
		{"whole array", `fsm m { outputs: outs; state A { } };`, "outs is an array; list single elements (outs(0))"},
		{"whole var array", `fsm m { latched: iarr; state A { } };`, "iarr[0]"},
		{"pin index style", `fsm m { outputs: outs[1]; state A { } };`, "pin array elements are written outs(1)"},
		{"var index style", `fsm m { latched: iarr(1); state A { } };`, "variable array elements are written iarr[1]"},
		{"index range", `fsm m { outputs: outs(3); state A { } };`, "index 3 out of range for outs[3]"},
		{"scalar indexed", `fsm m { outputs: out1(0); state A { } };`, "out1 is not an array"},
		{"pointer", `fsm m { latched: dptr; state A { } };`, "pointer variable"},
		{"state_var float", `fsm m { state_var: dvar; state A { } };`, "state_var: dvar is a double variable"},
		{"state_var bit", `fsm m { state_var: out1; state A { } };`, "state_var: out1 is an out bit pin"},
		{"state_var io bit", `fsm m { state_var: iob; state A { } };`,
			"state_var: iob is an io bit pin; need an out or io s32/u32 pin or an integer variable"},
		{"output writes other", `fsm m { outputs: out1; state A { output { out1 = 1; out2 = 1; } } };`,
			"t.comp:30:53: fsm m: state A: output writes out2, which is not an output of this fsm"},
		{"output writes latched", `fsm m { latched: out1; state A { output { out1 = 1; } } };`,
			"state A: output writes out1, which is not an output of this fsm"},
		{"output writes state_var", `fsm m { state_var: ivar; state A { output { ivar++; } } };`,
			"state A: output writes ivar, which is not an output of this fsm"},
		{"output computed index", `fsm m { outputs: outs(0); state A { output { outs(i) = 1; } } };`,
			"state A: output writes outs(...) with a computed index, and not every element of outs is an output"},
		{"duplicate output", `fsm m { outputs: out1; state A { output { out1 = 1; } output { } } };`,
			"state A: duplicate output"},
		{"reset_outputs macro", `pin in bit m_reset_outputs; fsm m { state A { } };`,
			"m_reset_outputs would be the output reset macro of fsm m, but it is already the C name of an in bit pin"},
		{"input is own output, out pin", `fsm m { inputs: out1; outputs: out1; state A { } };`,
			"inputs: out1 is an output of this fsm"},
		{"timer_var int", `fsm m { timer_var: ivar; state A { } };`, "timer_var: ivar is an int variable"},
		{"timer_var in", `fsm m { timer_var: in1; state A { } };`, "timer_var: in1 is an in pin"},
		{"two lists", `fsm m { outputs: out1; latched: out1; state A { } };`, "more than one of outputs"},
		{"same list twice", `fsm m { outputs: out1, out1; state A { } };`, "more than one of outputs"},
		{"two fsms", `fsm m { outputs: out1; state A { } }; fsm n { latched: out1; state A { } };`,
			"out1 is already written by fsm m"},
		{"unknown target", `fsm m { state A { on (in1) -> B; } };`, "unknown target state B"},
		{"unknown any target", `fsm m { any { on (in1) -> B; } state A { } };`, "unknown target state B"},
		{"unknown timeout target", `fsm m { state A { timeout (1) -> B; } };`, "unknown target state B"},
		{"unknown initial", `fsm m { initial: B; state A { } };`, "initial state B is not declared"},
		{"io state_var, initial not first", `pin io u32 iost; fsm m { state_var: iost; initial: B; state A { on (in1) -> B; } state B { on (in1) -> A; } };`,
			"fsm m: initial state B is not the first state, but state_var iost is an io pin: a fresh signal holds 0, which restores the first state, so the initial state must come first"},
		{"timeout no any", `fsm m { state A { timeout (1); } };`, "needs 'any { timeout -> STATE; }'"},
		{"reads output", `fsm m { outputs: out1; state A { on (out1) -> A; } };`, "condition reads output out1"},
		{"reads output elem", `fsm m { outputs: outs(1); state A { on (outs(1) && in1) -> A; } };`, "condition reads output outs"},
		{"dup fsm", `fsm m { state A { } }; fsm m { state A { } };`, "fsm m already declared"},
		{"fsm named like pin", `fsm in1 { state A { } };`,
			"in1 would be the call macro of fsm in1, but it is already the C name of an in bit pin declared at t.comp:2:1"},
		{"state named run", `fsm m { state A { } state run { } };`,
			"m_run would be the constant of state run of fsm m, but it is already the run function of fsm m"},
		{"in macro vs pin", `pin in bit m_in; fsm m { state A { } };`,
			"m_in would be the state test macro of fsm m, but it is already the C name of an in bit pin"},
		{"fsm vs other fsm state", `fsm m { state x_run { } }; fsm m_x { state A { } };`,
			"m_x_run would be the run function of fsm m_x, but it is already the constant of state x_run of fsm m"},
		{"keyword", `fsm if { state A { } };`, "if would be the call macro of fsm if, but it is already a C keyword"},
		{"math function", `fsm fabs { state A { } };`, "fabs would be the call macro of fsm fabs, but it is already a name the generated code defines"},
		{"fperiod", `fsm fperiod { state A { } };`, "already a name the generated code defines"},
		{"reserved", `fsm __x { state A { } };`, "fsm __x: names starting with __ are reserved"},
		{"enum tag", `pin in bit m_state; fsm m { state A { } };`,
			"m_state would be the enum tag of fsm m, but it is already the C name of an in bit pin"},
		{"framework name", `fsm inst { state start { } };`,
			"inst_start would be the constant of state start of fsm inst, but it is already a name the generated code defines"},
		{"funct name", `fsm funct { state _ { } };`,
			"funct__ would be the constant of state _ of fsm funct, but it is already the C function of function _"},
		{"header prefix", `fsm hal { state A { } };`, "hal_in would be the state test macro of fsm hal, but names starting with hal_ are reserved"},
		{"header macro prefix", `fsm CMOD { state ABI_VERSION { } };`,
			"CMOD_in would be the state test macro of fsm CMOD, but names starting with CMOD_ are reserved"},
		{"fsms run each other", `fsm m { state A { during { n(); } } }; fsm n { state X { during { m(); } } };`,
			"fsm n: fsms run each other (m -> n -> m); the calls would recurse without end"},
		{"fsm runs itself", `fsm m { state A { on_enter { m(); } } };`,
			"fsm m: fsms run each other (m -> m)"},
		{"state_var too narrow", "variable int8_t sv; fsm m { state_var: sv; " + manyStates(129) + " };",
			"state_var: sv is int8_t, which holds state numbers up to 127; the fsm has 129 states"},
		{"state named in", `fsm m { state in { } };`,
			"m_in would be the constant of state in of fsm m, but it is already the state test macro of fsm m"},
		{"enable reads output", `fsm m { outputs: out1; enable: (out1); state A { } };`, "enable reads output out1"},
		{"timeout reads output", `fsm m { outputs: out1; any { timeout -> A; } state A { timeout (out1); } };`,
			"timeout reads output out1"},
		{"input twice", `fsm m { inputs: in1, in1; state A { } };`, "inputs: in1 is listed twice"},
		{"input is output", `fsm m { inputs: in1, dvar; outputs: dvar; state A { } };`, "inputs: dvar is an output of this fsm"},
		{"octal zero", `fsm m { any { timeout -> A; } state A { timeout (00s); } };`, "write 0s"},
		{"hex unit", `fsm m { any { timeout -> A; } state A { timeout (0x10s); } };`, "timeout literal 0x10s: a unit needs a decimal number"},
		{"hidden", `variable int __fsm_m_timer; fsm m { state A { } };`, "__fsm_m_timer would be a hidden variable of fsm m"},
		{"reads every output elem", `fsm m { outputs: outs(0), outs(1), outs(2); state A { on (outs(i)) -> A; } };`,
			"condition reads outs(...), and every element of outs is an output"},
		{"octal timeout", `fsm m { any { timeout -> A; } state A { timeout (010s); } };`,
			"timeout literal 010s has a leading 0, which C reads as octal; write 10s"},
		{"octal without unit", `fsm m { any { timeout -> A; } state A { timeout (010); } };`,
			"timeout literal 010 has a leading 0, which C reads as octal; write 10"},
		{"octal with integer suffix", `fsm m { any { timeout -> A; } state A { timeout (prm * 010u); } };`,
			"timeout literal 010u has a leading 0, which C reads as octal; write 10u"},
		{"state_var bool", `variable bool bv; fsm m { state_var: bv; state A { } };`, "state_var: bv is a bool variable"},
		{"fsm named like function", `fsm _ { state A { } };`, "has the name of a function"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse("t.comp", checkHeader+tc.body+"\n;;\nm();\n")
			if err == nil {
				t.Fatalf("expected error containing %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err, tc.want)
			}
		})
	}
}

func TestFSMCheckAccepts(t *testing.T) {
	src := checkHeader + `fsm m {
    inputs: in1, ina(1), ivar, iarr[0];
    outputs: out1 = prm, outs(0), dvar;
    latched: outs(1), iarr[1], iob;
    state_var: ustate;
    timer_var: fvar;
    state A { on (in1 && iob && ina(1) && ivar && iarr[0] && prm) -> B; }
    state B { on (ustate == 1 && fvar > 1.0 && outs(1) && iarr[1]) -> A; }
};
fsm n { state_var: ivar; timer_var: fsm_timer; state X { on (in2) -> Y; } state Y { on (!in2) -> X; } };
pin io u32 iost;
pin out bit o2;
pin out bit o3;
fsm k {
    inputs: out2;
    outputs: outs(2), o3 = 1;
    persistent: o2;
    state_var: iost;
    state P { output { int v = out2; outs(2) = v; o3 = 0; } on (out2) -> Q; }
    state Q { output { outs(2) = 1; } during { o2 = !o2; } on (!out2 && o2) -> P; }
};
` + "\n;;\nout2 = in1; m(); n(); k(); if (!in2) k_reset_outputs();\n"
	pkg := parseFSMSrc(t, src)
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings:\n%s", strings.Join(pkg.Warnings, "\n"))
	}
}

func TestFSMCheckWarnings(t *testing.T) {
	cases := []struct {
		name, body, code string
		want             []string // each must appear in some warning
	}{
		{"sensitivity", `fsm m { inputs: in1; state A { on (in1 && in2 && prm && fabs(x.in2) > 0 && p->ack) -> A; } };`, "m();",
			[]string{"t.comp:30:43: fsm m: condition reads in2, which is not in inputs"}},
		{"no inputs list, no check", `fsm m { state A { on (in2) -> A; } };`, "m();", nil},
		{"unlisted write", `fsm m { inputs: in1; state A { on_enter { ivar = 1; } during { int k = 0; k++; out1 = in1; } on (in1) -> A { outs(1) = 1; } } };`, "m();",
			[]string{"fsm m: state A: on_enter writes ivar, which is not in outputs, latched or persistent",
				"fsm m: state A: during writes out1, which is not in outputs, latched or persistent",
				"fsm m: state A: action of on -> A writes outs(1), which is not in outputs, latched or persistent"}},
		{"unlisted write, input", `fsm m { inputs: in1, iob; state A { on (in1 && iob) -> A { iob = 0; } } };`, "m();",
			[]string{"fsm m: state A: action of on -> A writes iob, which is not in outputs, latched or persistent"}},
		{"unlisted write, any", `fsm m { inputs: in1; any { on (in1) -> B { ivar = 0; } } state A { on (!in1) -> B; } state B { on (!in1) -> A; } };`, "m();",
			[]string{"fsm m: any: action of on -> B writes ivar"}},
		{"unlisted write, computed index", `fsm m { inputs: in1; outputs: outs(1); state A { during { outs(ivar) = 1; } on (in1) -> A; } };`, "m();",
			[]string{"state A: during writes outs(...) with a computed index; not every element of outs is in outputs, latched or persistent"}},
		{"listed writes", `fsm m { inputs: in1; outputs: out1; latched: ivar; persistent: iob, outs(1) = 1;
state A { on_enter { out1 = in1 && iob; } during { ivar++; outs(1) = 0; } on (in1 && iob && ivar && outs(1)) -> A { iob = 0; } } };`, "m();\niob = 1; outs(1) = 1; ivar = 0;", nil},
		{"during writes output, computed index", `fsm m { outputs: outs(1); latched: ivar; state A { during { outs(ivar) = 0; ivar++; } on (in1) -> A; } };`, "m();",
			[]string{"fsm m: state A: during writes outs(...) with a computed index, which may hit the outputs outs(1); set outputs in an output block"}},
		{"no inputs list, no write check", `fsm m { state A { during { out1 = 1; } on (in1) -> A; } };`, "m();", nil},
		{"write to another fsm's latched and persistent", `fsm n { latched: ivar; persistent: iob; state A { on (in1) -> A; } };
fsm m { inputs: in1; state A { during { ivar = 0; iob = 0; } on (in1) -> A; } };`, "m(); n();", nil},
		{"unlisted write, another fsm lists another element", `fsm n { outputs: outs(1); state X { on (in1) -> X; } };
fsm m { inputs: in1; state A { during { outs(2) = 1; } on (in1) -> A; } };`, "m(); n();",
			[]string{"fsm m: state A: during writes outs(2), which is not in outputs, latched or persistent"}},
		{"output and blocks write a param", `fsm m { inputs: in1; outputs: out1; state A { output { prm = 1; out1 = 1; } during { prm = 2; } on (in1) -> A { prm = 3; } } };`, "m();", nil},
		{"element sensitivity", `fsm m { inputs: ina(1); state A { on (ina(1) || ina(2)) -> A; } };`, "m();",
			[]string{"condition reads ina(2), which is not in inputs"}},
		{"computed index", `fsm m { inputs: ina(1); state A { on (ina(i)) -> A; } };`, "m();",
			[]string{"reads ina(...) with a computed index; it cannot be matched"}},
		{"computed output index", `fsm m { inputs: in1; outputs: outs(1); state A { on (outs(i) && in1) -> A; } };`, "m();",
			[]string{"condition reads outs(...) with a computed index; of its elements, the outputs outs(1) always hold"}},
		{"whole output array", `fsm m { inputs: in1; outputs: outs(1); state A { on (any_set(outs) && in1) -> A; } };`, "m();",
			[]string{"condition reads outs as a whole; of its elements, the outputs outs(1) always hold"}},
		{"whole input array", `fsm m { inputs: iarr[0]; state A { on (sum(iarr) > 0) -> A; } };`, "m();",
			[]string{"condition reads iarr as a whole; it cannot be matched against inputs"}},
		{"unread input", `fsm m { inputs: in1, in2, ina(2); state A { on (in1 && ina(1)) -> A; } };`, "m();",
			[]string{"input in2 is never read", "input ina(2) is never read"}},
		{"read in action", `fsm m { inputs: in1, in2; outputs: out1; state A { on (in1) -> A { out1 = in2; } } };`, "m();", nil},
		{"write outside", `fsm m { outputs: out1, outs(1); state_var: fsm_state; state A { on (in1) -> A; } };`,
			"m();\nout1 = 1; out2 = 1; outs(1) |= 1; outs(2) = 1; outs(i) = 0; fsm_state++; --fsm_state; x.out1 = 1;",
			[]string{"t.comp:33:1: out1 is the output of fsm m; the fsm writes its own value to it at the end of every run",
				"33:21: outs(1) is the output of fsm m", "33:48: write to outs(...) may hit outs(1), the output of fsm m",
				"33:61: fsm_state is the state_var of fsm m; the state changes only through transitions",
				"33:76: fsm_state is the state_var of fsm m"}},
		{"write io state_var", `pin io s32 iost; fsm m { state_var: iost; state A { on (in1) -> A; } };`, "m();\niost = 0;",
			[]string{"t.comp:33:1: iost is the state_var of fsm m; the fsm writes its own value to it at the end of every run"}},
		{"comment continuation", `fsm m { outputs: out1; state A { on (in1) -> A; } };`, "m(); // note \\\nout1 = 1;", nil},
		{"write from another fsm", `fsm m { outputs: out1; state A { on (in1) -> A; } };
fsm n { outputs: out2; state_var: fsm_state; timer_var: fsm_timer;
    state X { during { out1 = 1; fsm_state = 0; } on (in2) -> X { fsm_timer = 0; out2 = 1; } } };`, "m(); n();",
			[]string{"t.comp:32:24: fsm n: out1 is the output of fsm m; the fsm writes its own value to it",
				"32:34: fsm n: fsm_state is the state_var of this fsm; the state changes only through transitions",
				"32:67: fsm n: fsm_timer is the timer_var of this fsm"}},
		{"unreachable", `fsm m { state A { on (in1) -> A; } state B { on (in1) -> A; } };`, "m();",
			[]string{"state B is unreachable", "state A has no way out"}},
		{"self loop only", `fsm m { state A { on (in1) -> B; } state B { on (in1) -> B; } };`, "m();",
			[]string{"state B has no way out"}},
		{"internal timeout is no way out", `fsm m { inputs: in1; latched: ivar; state A { on (in1) -> B; } state B { timeout (1) { ivar++; } } };`, "m();",
			[]string{"state B has no way out"}},
		{"internal timeout, unlisted write", `fsm m { inputs: in1; state A { on (in1) -> A; timeout (1) { ivar = 1; } } };`, "m();",
			[]string{"fsm m: state A: action of internal timeout writes ivar, which is not in outputs, latched or persistent"}},
		{"internal timeout does not use any timeout", `fsm m { inputs: in1; latched: ivar; any { timeout -> A; } state A { on (in1) -> A; timeout (1) { ivar++; } } };`, "m();",
			[]string{"any timeout is never used"}},
		{"internal on is no way out", `fsm m { inputs: in1; latched: ivar; state A { on (in1) -> B; } state B { on (in1) { ivar++; } } };`, "m();",
			[]string{"state B has no way out"}},
		{"internal on, unlisted write", `fsm m { inputs: in1; state A { on (in1) { ivar = 1; } on (!in1) -> A; } };`, "m();",
			[]string{"fsm m: state A: action of internal on writes ivar, which is not in outputs, latched or persistent"}},
		{"internal on, sensitivity", `fsm m { inputs: in1; latched: ivar; state A { on (in2) { ivar = 1; } on (!in1) -> A; } };`, "m();",
			[]string{"condition reads in2, which is not in inputs"}},
		{"unreachable cycle", `fsm m { state A { on (in1) -> A; } state B { on (in1) -> C; } state C { on (in1) -> B; } };`, "m();",
			[]string{"state B is unreachable", "state C is unreachable"}},
		{"any timeout never used", `fsm m { any { timeout -> A { out1 = 1; } } state A { on (in1) -> B; } state B { on (in1) -> A; } };`, "m();",
			[]string{"any timeout is never used: no state hands its timeout to it"}},
		{"any on never fires", `fsm m { any { on (in1) -> A { out1 = 1; } } state A { } };`, "m();",
			[]string{"any on -> A never fires: A is the only reachable state"}},
		{"computed write, other fsm first", `fsm n { outputs: outs(0); state X { during { outs(i) = 1; } on (in1) -> X; } };
fsm m { outputs: outs(1); state A { on (in1) -> A; } };`, "m(); n();",
			[]string{"fsm n: write to outs(...) may hit outs(1), the output of fsm m"}},
		{"unused any timeout", `fsm m { any { timeout -> B; } state A { on (in1) -> A; } state B { on (in1) -> A; } };`, "m();",
			[]string{"state B is unreachable"}},
		{"any is a way out", `fsm m { any { on (in1) -> A; timeout -> A; } state A { on (in2) -> B; } state B { timeout (1); } };`, "m();", nil},
		{"one fp function is enough", `fsm m { state A { on (in1) -> B; } state B { on (in1) -> A; } }; function f nofp;`,
			"FUNCTION(_) { m(); } FUNCTION(f) { }", nil},
		{"never called", `fsm m { state A { on (in1) -> B; } state B { on (in1) -> A; } };`, "mm(); /* m() */ \"m()\";",
			[]string{"m() is never called"}},
		{"called from a nofp function body",
			`fsm m { state A { on (in1) -> B; } state B { timeout (1ms) -> A; } }; function f nofp;`,
			"FUNCTION(_) { } FUNCTION(f) { m(); }",
			[]string{"function f is nofp, but runs fsm m, which uses floating point (timeout, timer_var)"}},
		{"nofp through a parent fsm",
			`fsm child { state A { on (in1) -> B; } state B { timeout (1ms) -> A; } };
fsm par { state X { during { child(); } on (in1) -> Y; } state Y { on (!in1) -> X; } }; function f nofp;`,
			"FUNCTION(_) { } FUNCTION(f) { par(); }",
			[]string{"function f is nofp, but runs fsm child, which uses floating point"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pkg := parseFSMSrc(t, checkHeader+tc.body+"\n;;\n"+tc.code+"\n")
			// Most cases use a one-state machine; its "no way out" is only
			// of interest where a case asks for it.
			var ws []string
			for _, w := range pkg.Warnings {
				if !strings.Contains(w, "no way out") || strings.Contains(strings.Join(tc.want, "|"), "no way out") {
					ws = append(ws, w)
				}
			}
			got := strings.Join(ws, "\n")
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("no warning containing %q in:\n%s", w, got)
				}
			}
			if tc.want == nil && got != "" {
				t.Errorf("unexpected warnings:\n%s", got)
			}
		})
	}
}

func TestRewriteTimeUnits(t *testing.T) {
	cases := map[string]string{
		"60":                     "60",
		"60s":                    "(60)",
		"1.5ms":                  "(1.5 * 1e-3)",
		"wait_ms * 1ms":          "wait_ms * (1 * 1e-3)",
		"2us + 3ns":              "(2 * 1e-6) + (3 * 1e-9)",
		"1e3us":                  "(1e3 * 1e-6)",
		".5s":                    "(.5)",
		"x.s + f(\"5s\") /*5s*/": "x.s + f(\"5s\") /*5s*/",
		"0x5s + 5min + 1.0f":     "0x5s + 5min + 1.0f",
		"a\n  + 5ms":             "a\n  + (5 * 1e-3)",
	}
	for in, want := range cases {
		if got := rewriteTimeUnits(in); got != want {
			t.Errorf("rewriteTimeUnits(%q) = %q, want %q", in, got, want)
		}
	}
}

// Only an fsm with a timeout or timer_var uses floating point.  Without
// FUNCTION() the verbatim C is the body of the one function; a call from a
// helper of the user's cannot be attributed, and is reported when every
// function is nofp.
func TestFSMCheckNoFP(t *testing.T) {
	header := `component t "x";
pin in bit a;
function _ nofp;
fsm m { state A { on (a) -> B; } state B { on (!a) -> A; } };
fsm n { state A { on (a) -> B; } state B { timeout (1ms) -> A; } };
;;
`
	for code, want := range map[string]string{
		"m(); n();": "t.comp:3:1: function _ is nofp, but runs fsm n, which uses floating point (timeout, timer_var)",
		"static void h(inst_t *__comp_inst, long period) { m(); n(); }\nFUNCTION(_) { h(__comp_inst, period); }": "t.comp:5:1: fsm n uses floating point (timeout, timer_var), but every function is nofp",
	} {
		pkg := parseFSMSrc(t, header+code+"\n")
		got := strings.Join(pkg.Warnings, "\n")
		if !strings.Contains(got, want) || strings.Contains(got, "fsm m,") || strings.Contains(got, "fsm m uses") {
			t.Errorf("%s:\nwarnings: %s\nwant %s", code, got, want)
		}
	}
}

// An fsm run from another fsm's block is called; an fsm called only by an
// fsm that is never called is not reported twice.  An input array read as
// a whole (passed to a function) counts as reading every element.
func TestFSMCheckChildAndWholeArray(t *testing.T) {
	for _, tc := range []struct {
		name, body, code string
		want             []string // the complete list of warnings
	}{
		{"child", `fsm child { state A { on (in1) -> B; } state B { on (!in1) -> A; } };
fsm par { state X { during { child(); } on (in1) -> Y; } state Y { on (!in1) -> X; } };`, "par();", nil},
		{"uncalled parent", `fsm child { state A { on (in1) -> B; } state B { on (!in1) -> A; } };
fsm par { state X { during { child(); } on (in1) -> Y; } state Y { on (!in1) -> X; } };`, "",
			[]string{"t.comp:31:1: fsm par: par() is never called"}},
		{"whole array read", `fsm m { inputs: in1, iarr[0], iarr[1]; outputs: out1; state A { on (in1) -> B { out1 = sum(iarr); } } state B { on (!in1) -> A; } };`,
			"m();", nil},
		// sizeof does not read: not an output read, not an unlisted input.
		{"sizeof", `fsm m { inputs: in1; outputs: outs(0), outs(1), outs(2);
state A { on (in1 && sizeof outs(0) > 0 && sizeof iarr > 0) -> B; } state B { on (!in1) -> A; } };`,
			"m();", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pkg := parseFSMSrc(t, checkHeader+tc.body+"\n;;\n"+tc.code+"\n")
			if !reflect.DeepEqual(pkg.Warnings, tc.want) {
				t.Errorf("warnings %q, want %q", pkg.Warnings, tc.want)
			}
		})
	}
}

// manyStates returns n states in a chain, S0 -> S1 -> ... -> S0.
func manyStates(n int) string {
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, "state S%d { on (in1) -> S%d; } ", i, (i+1)%n)
	}
	return b.String()
}

// A narrow state_var type is accepted up to the states it can number.
func TestFSMStateVarRange(t *testing.T) {
	for _, tc := range []struct {
		typ string
		n   int
		ok  bool
	}{
		{"uint8_t", 256, true}, {"uint8_t", 257, false},
		{"char", 128, true}, {"char", 129, false},
		{"int16_t", 300, true}, {"int", 300, true},
	} {
		src := checkHeader + "variable " + tc.typ + " sv; fsm m { state_var: sv; " + manyStates(tc.n) + "};\n;;\nm();\n"
		_, err := Parse("t.comp", src)
		if (err == nil) != tc.ok {
			t.Errorf("%s with %d states: err %v, want ok %v", tc.typ, tc.n, err, tc.ok)
		}
	}
}

// The nofp warnings come in the order the functions are declared, the same
// on every run.
func TestFSMNoFPWarningOrder(t *testing.T) {
	src := fsmHeader + `function f2 nofp;
function f1 nofp;
fsm m { state A { timeout (1s) -> B; } state B { timeout (1s) -> A; } };
;;
FUNCTION(_) { }
FUNCTION(f1) { m(); }
FUNCTION(f2) { m(); }
`
	var first []string
	for i := 0; i < 20; i++ {
		pkg := parseFSMSrc(t, src)
		if i == 0 {
			first = pkg.Warnings
			if len(first) != 2 || !strings.Contains(first[0], "function f2 is nofp") || !strings.Contains(first[1], "function f1 is nofp") {
				t.Fatalf("warnings %q, want f2 then f1", first)
			}
		} else if !reflect.DeepEqual(pkg.Warnings, first) {
			t.Fatalf("run %d: warnings %q, first run %q", i, pkg.Warnings, first)
		}
	}
}

// Every integer C type may hold the state number.
func TestFSMStateVarIntegerTypes(t *testing.T) {
	for _, typ := range []string{"uint8_t", "int8_t", "char", "unsigned", "rtapi_u8", "rtapi_s64", "size_t"} {
		src := checkHeader + "variable " + typ + ` sv; fsm m { state_var: sv; state A { on (in1) -> B; } state B { on (!in1) -> A; } };` + "\n;;\nm();\n"
		if _, err := Parse("t.comp", src); err != nil {
			t.Errorf("%s: %v", typ, err)
		}
	}
}

// A unit literal is rewritten to generated text of another length; the user
// text after it stays a fragment of its own, with its line and column.
func TestTimeoutPiecesKeepColumns(t *testing.T) {
	c := cfrag{Pos: ast.Pos{File: "f", Line: 7, Col: 12}, Indent: "  ", Text: "1s\n + 2ms + wait_s"}
	var got []string
	for _, p := range timeoutPieces(c) {
		if p.user != nil {
			got = append(got, "user "+p.user.Text+" @"+p.user.Pos.String()+" indent "+p.user.Indent)
		} else {
			got = append(got, "gen "+p.gen)
		}
	}
	want := []string{
		"gen (1)",
		"user \n +  @f:7:14 indent     ",
		"gen (2 * 1e-3)",
		"user  + wait_s @f:8:7 indent       ",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("pieces\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := rewriteTimeUnits(c.Text); got != "(1)\n + (2 * 1e-3) + wait_s" {
		t.Errorf("rewriteTimeUnits = %q", got)
	}
}

// Names that only look alike do not collide.
func TestFSMNamesAccepted(t *testing.T) {
	src := `component t "x";
pin in bit a;
function _;
fsm p { state A { on (a) -> B; } state B { on (!a) -> A; } };
fsm p_q { state A { on (a) -> B; } state B { on (!a) -> A; } };
fsm s { state any { on (a) -> run_x; } state run_x { on (!a) -> any; } };
;;
p(); p_q(); s();
`
	pkg := parseFSMSrc(t, src)
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings:\n%s", strings.Join(pkg.Warnings, "\n"))
	}
}

// state_var and timer_var may be array elements; indexes may carry integer
// suffixes; a state may be named like the enum tag.
func TestFSMElementVars(t *testing.T) {
	src := `component t "x";
pin in bit a;
pin in bit ina#[2];
pin out s32 sp#[2];
variable double tarr[2];
function _;
fsm m { inputs: a, ina(1u); state_var: sp(1); timer_var: tarr[0];
    state state { on (ina(1u) && tarr[0] > 1) -> X; } state X { on (!a) -> state; } };
;;
m();
`
	pkg := parseFSMSrc(t, src)
	if len(pkg.Warnings) != 0 {
		t.Errorf("unexpected warnings:\n%s", strings.Join(pkg.Warnings, "\n"))
	}
	f := pkg.Component.FSMs[0]
	if f.StateVar != "sp(1)" || f.TimerVar != "tarr[0]" {
		t.Errorf("state_var %q timer_var %q", f.StateVar, f.TimerVar)
	}
	var epi strings.Builder
	for _, fr := range pkg.Component.GenEpilogue {
		epi.WriteString(fr.Text)
	}
	for _, want := range []string{"sp(1) = m_state;", "tarr[0] = __fsm_m_timer * 1e-9;"} {
		if !strings.Contains(epi.String(), want) {
			t.Errorf("generated code lacks %q", want)
		}
	}
}

// A statement expression may hold ';' inside a condition.
func TestParseFSMStatementExpression(t *testing.T) {
	parseFSMSrc(t, fsmHeader+`fsm m { state A { on (({ int x = in1; x; })) -> A; } };`+fsmCall)
}

// Two outputs that spell the same shadow are refused by the name check, not
// by the C compiler as a duplicate member: a pin-array element and a pin
// named like it, and the outputs of two fsms whose names nest.
func TestFSMOutputShadowNamesClash(t *testing.T) {
	for name, src := range map[string]string{
		"array element and a pin named like it": `component t "x";
pin in bit a;
pin out bit arr-#[2];
pin out bit arr-1;
function _;
fsm m { outputs: arr(1), arr_1; state A { on (a) -> B; } state B { on (!a) -> A; } };
;;
m();
`,
		"outputs of nested fsm names": `component t "x";
pin in bit a;
pin out bit o-x;
pin out bit x;
function _;
fsm m { outputs: o_x; state A { on (a) -> B; } state B { on (!a) -> A; } };
fsm m_o { outputs: x; state A { on (a) -> B; } state B { on (!a) -> A; } };
;;
m(); m_o();
`,
	} {
		_, err := Parse("t.comp", src)
		if err == nil || !strings.Contains(err.Error(), "the shadow of output") {
			t.Errorf("%s: err = %v, want the shadow name clash refused", name, err)
		}
	}
}
