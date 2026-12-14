// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

// This file wires M-code handler registration from Go into the interpreter's
// user_defined_function slots, and provides the C callback that the interpreter
// calls when it encounters M100-M199 during execution.

/*
#include <stdint.h>
#include "task_interp_shim.h"

// Forward declaration of the Go callback.
extern void goMcodeCallback(uintptr_t ctx, int num, double arg1, double arg2);

// C trampoline that matches the user_defined_function signature. ctx is the
// interpreter's user_defined_ctx: a cgo.Handle of the Canon of the task that
// owns this interpreter.
static void mcode_trampoline(void *ctx, int num, double arg1, double arg2) {
    goMcodeCallback((uintptr_t)ctx, num, arg1, arg2);
}

// Register the trampoline for a given slot.
static void register_mcode_slot(void *handle, int idx) {
    interp_set_user_defined_function(handle, idx, mcode_trampoline);
}

// The handle travels as an integer: a cgo.Handle is no Go pointer.
static void set_mcode_ctx(void *handle, uintptr_t ctx) {
    interp_set_user_defined_ctx(handle, (void *)ctx);
}
*/
import "C"
import (
	"log/slog"
	"runtime/cgo"
)

// goMcodeCallback is called from the interpreter (via C trampoline) when
// M100-M199 is encountered during Read/Execute. num is 0-99 (= mcode - 100).
// ctx names the Canon of the task whose interpreter it is: each instance's
// M-codes go to its own task, however many run in the process.
//
//export goMcodeCallback
func goMcodeCallback(ctx C.uintptr_t, num C.int, arg1, arg2 C.double) {
	mcode := int32(num) + 100
	if ctx == 0 {
		// Cannot happen: the slots and the ctx are registered together. Said
		// out loud anyway: the interpreter carries on as if it had run.
		slog.Error("task: M-code reached an interpreter without its task; not run", "mcode", mcode)
		return
	}
	canon, ok := cgo.Handle(ctx).Value().(*Canon)
	if !ok || canon == nil {
		slog.Error("task: M-code context holds no canon; not run", "mcode", mcode)
		return
	}
	p := float64(arg1)
	q := float64(arg2)

	// Drain the motion queue (flush chained readahead + WaitForMotion) before
	// the M-code handler starts — 2.9 emcSystemCmdHelper: "we call FINISH()
	// to flush any linked motions before the M1xx call, otherwise they would
	// mix badly".
	canon.Finish()

	// Enqueue the M-code command for the sequencer.
	canon.enqueue(&McodeCmd{
		Mcode: mcode,
		P:     p,
		Q:     q,
	})
}

// RegisterAllMcodeSlots registers the Go trampoline for all 100 M-code slots
// (M100-M199), dispatching to canon. The handle that carries it lives until
// Destroy; registering again replaces it.
func (i *CInterp) RegisterAllMcodeSlots(canon *Canon) {
	h := cgo.NewHandle(canon)
	C.set_mcode_ctx(i.handle, C.uintptr_t(h))
	if i.mcodeCtx != 0 {
		i.mcodeCtx.Delete()
	}
	i.mcodeCtx = h
	for idx := 0; idx < mcodeHandlerNum; idx++ {
		C.register_mcode_slot(i.handle, C.int(idx))
	}
}
