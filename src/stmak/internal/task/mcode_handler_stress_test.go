// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package task

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// errStressAbort stands in for the sequencer's context.Canceled abort return.
var errStressAbort = errors.New("aborted")

// execOnce models McodeCmd.Execute: Submit, then poll for completion until it
// reports done or the abort channel fires. Returns errStressAbort when the wait
// was cut short by an abort (the real Execute returns context.Canceled) -- the
// one path that leaves Execute WITHOUT having collected its job's result. The
// token is carried through as the job's Q so the handler can echo it back,
// letting the caller prove the result it collected belongs to THIS job.
func execOnce(h *mcodeHandler, mcode int, token float64, abort <-chan struct{}) (int, error) {
	sub, err := h.Submit(mcode, 0, token, abort)
	if errors.Is(err, context.Canceled) {
		return 0, errStressAbort // abort landed before the worker took the job
	}
	if err != nil {
		return 0, err
	}
	// pollInterval is 10ms in the sequencer; tick faster so the test covers many
	// more Submit/completion interleavings per second than production does.
	tick := time.NewTicker(50 * time.Microsecond)
	defer tick.Stop()
	for {
		select {
		case <-abort:
			return 0, errStressAbort
		case <-tick.C:
			if r, done := sub.check(); done {
				return r, nil
			}
		}
	}
}

// TestMcodeHandlerConcurrentAbort hammers Abort from several goroutines while
// jobs are being submitted. Abort's check-and-close must be atomic: two aborts
// racing (there are three abort paths plus Stop) would otherwise both see an
// open channel and double-close it, panicking the process.
func TestMcodeHandlerConcurrentAbort(t *testing.T) {
	h := newMcodeHandler()
	defer h.Stop()

	if err := h.RegisterHandler(100, func(call *McodeCall) int { return 0 }); err != nil {
		t.Fatal(err)
	}

	// Release the aborters from a common start signal so they collide on the
	// same fresh abortCh: a loose loop almost never lands two in the window
	// together, and would pass against the unlocked check-and-close it guards.
	for round := 0; round < 20000; round++ {
		h.mu.Lock()
		h.abortCh = make(chan struct{}) // as Submit does for each new job
		h.mu.Unlock()

		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				h.Abort()
			}()
		}
		close(start)
		wg.Wait() // a double-close would have panicked the process by now
	}
}

// TestMcodeHandlerNoResultCrosstalk drives the M-code handshake the way the
// sequencer does, with aborts cutting the wait short while a handler is still
// running. That is the interleaving the queue-buster tests hit (~1100 M-codes
// with tool-change queue-busters sprinkled through), and it is where a
// completion can be credited to the wrong job.
//
// The invariant under test is the one the classic mdi-queue test asserts at the
// G-code level -- every M-code fires, none are dropped: an Execute that reports
// success MUST correspond to a handler invocation that actually happened.
func TestMcodeHandlerNoResultCrosstalk(t *testing.T) {
	h := newMcodeHandler()
	defer h.Stop()

	var mu sync.Mutex
	ran := 0 // handler invocations that actually completed
	if err := h.RegisterHandler(100, func(call *McodeCall) int {
		// Long enough that an abort can land while the handler is mid-run.
		time.Sleep(200 * time.Microsecond)
		mu.Lock()
		ran++
		mu.Unlock()
		// Echo this job's unique token straight back as the result code. If a
		// completion is ever delivered to the wrong waiter, the token it reads
		// back will not match the one it submitted -- caught directly, instead
		// of hidden by the aggregate ran>=completed tally (a mis-credited
		// completion still eventually runs SOME handler, so that tally
		// re-balances and never fires; only per-job identity exposes routing).
		return int(call.Q)
	}); err != nil {
		t.Fatal(err)
	}

	const iterations = 2000
	completed, aborted, busy, misrouted := 0, 0, 0, 0

	type outcome struct {
		result int
		err    error
	}

	for i := 0; i < iterations; i++ {
		abort := make(chan struct{})
		// Every other iteration gets an abort racing the handler's completion.
		if i%2 == 0 {
			go func() {
				time.Sleep(150 * time.Microsecond)
				close(abort)
			}()
		}

		// Unique, non-zero token for this job (0 is the abort/zero sentinel).
		token := i + 1

		done := make(chan outcome, 1)
		go func() {
			r, err := execOnce(h, 100, float64(token), abort)
			done <- outcome{r, err}
		}()

		select {
		case res := <-done:
			switch {
			case res.err == nil:
				completed++
				// The collected result MUST be this job's own token.
				if res.result != token {
					misrouted++
					t.Errorf("result crosstalk at iteration %d: collected result "+
						"%d but this job's token was %d -- a completion was "+
						"delivered to the wrong job", i, res.result, token)
				}
			case errors.Is(res.err, errStressAbort):
				aborted++
				// The sequencer aborted this job; tell the worker to stop, as
				// the real abort path does via Task.mcodeAbort.
				h.Abort()
			default:
				// "worker busy" -- Submit rejected the job outright.
				busy++
			}
		case <-time.After(condHang):
			t.Fatalf("WEDGE at iteration %d: Execute never observed completion "+
				"(worker idle with nothing left to run)", i)
		}
	}

	mu.Lock()
	actuallyRan := ran
	mu.Unlock()

	t.Logf("iterations=%d completed=%d aborted=%d worker-busy=%d handlers-ran=%d misrouted=%d",
		iterations, completed, aborted, busy, actuallyRan, misrouted)

	// Primary invariant: every success is delivered to the job that produced it
	// (checked per-iteration above via the token). The two tallies below are
	// secondary guards on the same handshake.

	// Every success must be backed by a real handler invocation. Aborted jobs
	// may or may not have run, so handlers-ran can legitimately EXCEED
	// completed -- but it can never fall short of it.
	if actuallyRan < completed {
		t.Errorf("result crosstalk: %d Executes reported success but only %d "+
			"handlers ran -- %d M-codes were silently credited to another job's "+
			"completion", completed, actuallyRan, completed-actuallyRan)
	}
	if busy > 0 {
		t.Errorf("Submit rejected %d jobs as \"worker busy\": the handshake lost "+
			"alignment between the sequencer and the worker", busy)
	}
}
