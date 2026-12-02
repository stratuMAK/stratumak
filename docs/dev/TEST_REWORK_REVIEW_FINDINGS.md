# Timing-independent tests (#73–#88) — Review Findings, open points

**Scope:** the changes merged between `v0.1.6` and `v0.1.7`: the test rework
("a verdict is correct by construction": #73, #77, #78, #83, #84) and the product
fixes it brought with it (#79 grip settle, #80 unload barrier, #81 subscribe
acknowledgement, #82 per-instance M-codes / halscope publish / stamps, #85, #86, #88
estop request tracking).

**Method:** five independent AI review passes over the merged diff on 2026-12-02
(HAL/RT C; pnptask; task/interp/persist; watch WebSocket; tests and the nightly
workflow), read-only. Findings marked `CONFIRMED` were checked against the code by a
second reader; `PLAUSIBLE` ones are consistent with the code but hinge on a timing or a
runtime fact nobody exercised.

**Status:** the findings that were fixed are in #87 and #88 and are not repeated here.
This file lists what is still open. None of it was judged to block 0.1.7.

---

## Product

### P1 — `addf` of a function while its component is being unloaded (LOW, PLAUSIBLE)

`src/stmak/internal/hallib/hal_lib.c`: `retire_funct_entry` counts the function's users
off at once, and `hal_del_functs_by_comp_ex` releases the HAL mutex before it waits for
the cycle barrier. An `addf <funct of the component> <thread>` arriving in that wait
(REST or halcmd; nothing serialises it against the launcher's unload) succeeds: the
function still exists and has no users. The barrier then returns, the launcher destroys
the module, and `free_funct_struct` removes the new entry under running threads — the
crash #80 removed for the ordinary unload.

Fix direction: mark a function whose entries are being retired for an unload and refuse
`addf` for it (or hold the removal and the destroy under one launcher-side lock that
`addf` also takes).

### P2 — pnptask: an unanswered grip check wakes the loop every servo cycle (LOW, CONFIRMED)

`src/stmak/internal/pnptask/machine.go`, `settleTime` with the re-arms in
`verifyRestoredHeld` and `updateManualGrip`. `PICK_SETTLE_TIME` defaults to 0, and since
#79 a settle time of 0 is one nanosecond, so a check that finds the picker not actuated
(air off after a restart with a held record, a manual close that does not actuate) is
due again on the next frame, for as long as the gripper does not answer. Before #79 the
2 ms margin made that every second or third cycle. Load only; no wrong verdict.

Fix direction: a floor for the re-arm of a check that was not answered (not for the
first judgement).

### P3 — Generated watch clients wait for the acknowledgement without a bound (LOW, CONFIRMED)

`src/stmak/internal/gmicompile/cgen/client_ts_ws.go`, `client_py_ws.go`. Against a server
that sends no `subscribed` (older than 0.1.7) the TypeScript stores never count as
connected and do not retry, and the Python `subscribe()` does not return. The generated
Python `WatchThread.start()` also hangs when a subscribe is refused (`_started` is never
set); it has no user in the tree. gmi's hand-written `WatchClient` is bounded.

### P4 — A subscription that an unload ends tells the client nothing (LOW, CONFIRMED)

`src/stmak/internal/apiserver/ws_handler.go`, `handleSubscribe` and
`UnregisterByInstance`. The acknowledgement is written without a look at the
subscription's context, so an unload between `trackSub` and the ack still answers
`subscribed`; and an unload at any later time ends the push loop silently. The stores
stay "connected" and `ErrorChannel` stays quiet.

### P5 — A cancelled subscription blocked in a write holds the connection's writer (LOW, CONFIRMED)

Same file. A push write to a client that stopped reading ends only with the write or
with the keepalive (10 s ping interval plus 5 s), and holds `writeMu` meanwhile: the
client's other acknowledgements and call results wait behind it. There is no write
deadline of its own. Nothing waits forever.

### P6 — streamer: `received` is exact for one writer only (LOW, CONFIRMED)

`src/hal/components/streamer.c`, `on_data_received`. Every connection runs its own
receive goroutine. Two writers can store the same `write_pos` while `received` counts
both, so "wait for `received == N`" holds for a single writer. The ring write had the
single-writer assumption before the pin existed.

### P7 — `PositionLogger` counts the server buffer as cleared before the clear is sent (LOW, PLAUSIBLE)

`src/gmi/python/positionlogger.py`, `_on_connect`: `_cleared_server` is set before
`clear_logger` goes out. A socket lost in between skips the clear on the reconnect and
delivers the previous session's points.

### P8 — persist: stamp overflow from a row written by an older version (LOW, PLAUSIBLE)

`src/stmak/internal/persist_sqlite/module.go`: `lastStamp + 1` is unguarded, and `Open`
seeds `lastStamp` from `MAX(updated)`. Versions before 0.1.7 accepted a caller's
`updated`; a row holding `MaxInt64` wraps the next stamp negative.

### P9 — tooltable compare-and-set against a direct persist write (OPEN since #82)

A `set_entry` sent to persist on tooltable's namespace bypasses tooltable's
compare-and-set. Needs a compare-and-set operation in persist itself.

### Noted, not from these changes

- `task/mcode_handler.go`: `abortCh` is replaced per job; an `Abort()` between the
  handler lookup and the swap closes the old channel, and the handler can run un-aborted.
- `launcher/cleanup.go`: `stopAPIServer` gives `Shutdown` 2 s and does not cover
  WebSocket connections; the "drained in-flight handlers" comment promises more.
- `task`: machine-on is accepted while the last request on user-enable-out is estop
  (transient estop-reset behind a relay, or a config without loopback), as in 2.9.

---

## Tests

### T1 — `tests/abort/mdi-after-abort`: a missed abort window passes (MED, CONFIRMED)

Whether the MDI went out while the stop was still running is written to `stderr` only,
which `runtests` removes for a passing test. A run in which the script was held past the
stop passes without having exercised what the rig exists for. The closing `e.poll()`
loop is an absence check on an asynchronous channel without an end marker.

Fix direction: prove the window in the servo thread (count an MDI move queued while the
planner still decelerates from the abort), and fail a run that missed it.

### T2 — `mqttbridge/bridge_test.go`: the stop test does not prove the join (LOW, CONFIRMED)

After `stop()` the test waits up to 30 s for the publish loops to be gone and then
compares counts. A `stop()` that does not join passes whenever the leaked loop ends
without one more publish, which is the usual case.

### T3 — `tests/gmi-shim/test.py`: two weak subscribe cases (LOW)

- `ack=False`: `ConnectionError` is also what a client that never connected gets, and
  nothing checks that the stub received the subscribe (CONFIRMED, vacuous).
- Refusal with `wait=1.0`: connect plus refusal has to fit into one second of wall time
  (PLAUSIBLE false failure under load).

### T4 — Absence checks on the error channel after a counted window (LOW, PLAUSIBLE)

`tests/homing/switch-jerk-frame-shift`, `tests/homing/cia402-early-attained`: the window
is counted in servo cycles, but `drain_errors()` is one non-blocking drain of a pushed
channel; a fault raised inside the window may not have arrived. `max-step` and the task
state still catch the main failure.

### T5 — Smaller ones (LOW, PLAUSIBLE)

- `wait_file_length` (motion-logger tests): lines written after the golden length was
  reached are not seen; `basic` with `compare=False` does not wait at all.
- `apiserver/ws_handler_test.go` (~l. 522): an ordering made by 40 ms sleeps; a stall
  leaves the guard unexercised (false pass only).
- `lib/python/stmak_test.py`, `drain_mdi`: a 0.5 s wall-clock debounce on not-ON.
- `pkg/pnproute/tpmodel_test.go`, `TestPlanPathCoatDrawings`: always skipped in CI (the
  CoatV2conf checkout is not there).
- `tests/tooledit` sends its stmakd output to `/dev/null`: outside the nightly's data
  race scan.
- vitest runs without per-test timeouts in the six webapps; a hung test is bounded only
  by the CI job's 60 minutes.

### Outside this review

The runtests the rework did not touch were audited on 2026-11-13; about 15 of them
still take a verdict from timing. That list is not part of this file.
