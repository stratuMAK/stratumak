// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package pnproute

import (
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// clockThreadCPUTime is Linux's CLOCK_THREAD_CPUTIME_ID, which package syscall
// does not name.
const clockThreadCPUTime = 3

// cpuTime runs fn on a locked OS thread and returns the CPU time that thread
// spent in it. A latency budget is judged on this, not on wall time: waiting
// for a CPU on a loaded host is not counted, so the verdict is the code's,
// not the host's. fn must do its work on the calling goroutine.
//
// The thread CPU-time clock is read, not getrusage(RUSAGE_THREAD): that one
// brings a running thread's time up to date only at scheduler ticks, so
// anything shorter than a tick reads as nothing.
func cpuTime(fn func()) time.Duration {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	before := threadCPU()
	fn()
	return threadCPU() - before
}

func threadCPU() time.Duration {
	var ts syscall.Timespec
	if _, _, errno := syscall.Syscall(syscall.SYS_CLOCK_GETTIME, clockThreadCPUTime,
		uintptr(unsafe.Pointer(&ts)), 0); errno != 0 {
		panic("clock_gettime(CLOCK_THREAD_CPUTIME_ID): " + errno.Error())
	}
	return time.Duration(ts.Nano())
}
