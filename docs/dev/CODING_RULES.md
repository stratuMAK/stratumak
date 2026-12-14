# stratuMAK coding rules

Most rules of this project are checked by a tool, and CI fails when one is
broken. This document names those tools and then lists the rules that no tool
checks. Where a rule and a tool disagree, the tool is right and this document
has a bug.

How to submit a change is in [CONTRIBUTING.md](../../CONTRIBUTING.md); how the
system is built is in [ARCHITECTURE.md](ARCHITECTURE.md).

## 1. Which language where

| Part | Language |
|---|---|
| Real-time code: HAL functions, drivers, motion | C, or the component languages `modcompile` compiles (`.comp`, `.st`) |
| Everything else in the server: services, sequencing, tooling, command-line programs | Go |
| APIs between modules and to clients | GMI IDL (`src/gmi/idl/*.gmi`); the code is generated |
| User interfaces | TypeScript and Vue, on a generated client |
| Build and test scripts | POSIX shell or Python |

**Python** is for tooling, tests and user interfaces that an integrator writes
for their own machine; a generated Python client exists for that. The core
must work without Python: no function a machine needs to run may depend on it.

**C++ and Tcl are being phased out.** The tree still contains both, inherited
from LinuxCNC. Do not add files in either language. Fixes to the existing code
are welcome until it is replaced.

## 2. What the tools check

| Language | Checked by | Command |
|---|---|---|
| Go | `gofmt`, `go vet`, golangci-lint (standard set, pinned version) | `make -C src stmak-check` |
| Go dependencies | every import pinned in `go.mod.in` | part of `stmak-check` |
| C | compiler warnings as errors, gcc and clang | `./configure --enable-werror` |
| C on the real-time path | clang function-effects analysis | `make -C src rt-effects-check` |
| C and shell | static analyzers | `scripts/check-static` |
| TypeScript and Vue | ESLint, `vue-tsc`, unit tests | `scripts/check-webapps.sh` |
| Licence tags | an `SPDX-License-Identifier` line in every web application and Go server source, one identifier per Go directory | `scripts/check-static` |
| Packaging | lintian, install and smoke test | `scripts/package-gate.sh` |

If a tool accepts it, the form is fine. Nobody argues about brace placement in
review.

Two things follow from this:

- **Do not silence a tool to get a change through.** No `//nolint`, no
  disabled warning, no excluded path without a reason in a comment that a
  reviewer accepts.
- **Generated code is never edited.** Everything under a `generated/`
  directory comes from `modcompile`. If the output is wrong, fix the generator
  or the IDL.

## 3. Rules for every language

- **Match the code around you.** Its naming, its density, its idiom. Do not
  bring a different house style into a file.
- **Use what is generated.** Where a GMI API exists, call it through the
  generated client or provider. Hand-written copies of wire types, enums or
  constants drift from the IDL and break silently.
- **No magic numbers.** A value with a meaning gets a name; if the IDL defines
  it, use the generated constant.
- **No compatibility shims.** No macro or wrapper whose only purpose is to keep
  an old name or an old behaviour alive. Change the callers.
- **The code describes what is, not what was.** No comments about how
  something used to work, no handling for configuration keys that were
  removed. History is in git.
- **Comments say why.** What the code does is in the code. Where a decision
  comes from a review finding or a design document, cite it
  (`// See ADS_REVIEW_FINDINGS.md A7`); those citations are relied on.
- **Every error is handled or visibly discarded.** In Go that means a check or
  an explicit `_ =` at the call. Pay particular attention to `Close` on
  anything that was written to.
- **React to events, do not poll.** Where a notification, a channel or a
  watch exists, use it. A timeout is for a peer that may really be gone, not a
  substitute for knowing when something is done.
- **One concern per unit.** A module that parses, decides and talks to
  hardware is three modules.
- **Lengths are millimetres, velocities millimetres per second** on every API.
  A client that shows inches converts at the display.
- **A path in a configuration or an API argument is a path on the server**,
  resolved against the configuration directory, never against the working
  directory of a client.

## 4. Real-time code

The real-time path is every function on a HAL thread, the EtherCAT master
cycle, and everything they call. On it you may not allocate memory, take a
lock a non-real-time thread can hold, call anything that can block, or call
into Go.

This is checked by the compiler, not left to care: functions on the path are
declared `STMAK_NONBLOCKING` and `rt-effects-check` verifies them
transitively. The full rules, and how to mark the rare call that cannot be
verified, are in [ARCHITECTURE.md §7](ARCHITECTURE.md#7-real-time-rules).

- A new real-time function is declared `STMAK_NONBLOCKING`.
- A `STMAK_NONBLOCKING_TRUSTED_BEGIN/END` block needs a comment that says why
  the call inside cannot block.
- Data shared between a real-time thread and anything else is exchanged
  without locks, and the comment at the declaration says which side writes.
- An effect that happens in the real-time cycle is tested in the real-time
  cycle. Observing it from outside through the REST interface shows a later
  state and gives wrong verdicts.

## 5. C

- Four spaces, no tabs, K&R braces, as in the surrounding code.
- A new HAL component is written as a `.comp` unless there is a reason it
  cannot be.
- When you change C inherited from LinuxCNC, compare the behaviour with
  LinuxCNC 2.9. A deliberate difference is stated in the pull request and
  recorded in [MISSING_FEATURES.md](MISSING_FEATURES.md) if a user can see it.

## 6. Go

- **Every goroutine has an owner.** The code that starts it also stops it and
  waits for it to end. The order in which things stop at shutdown is decided,
  not left to chance.
- No state at package level that a second instance of the module would share
  by accident.
- A new dependency is added to `go.mod.in` with a fixed version, and is worth
  a sentence in the pull request: what it is for and why the standard library
  does not do.
- The race detector runs nightly over the unit tests and the machine tests.
  A data race it finds is a bug, including one in a test.

## 7. TypeScript and Vue

- The generated client under `src/generated/` is the only way to the server.
- No formatter is enforced; follow the file you are in.
- State that the server owns stays on the server. The client shows it and
  sends requests; it does not keep its own version of the truth.

## 8. Tests

- **Every fix has a test that fails without it.** Check that it does: revert
  the fix and watch the test fail.
- **No verdict from elapsed time.** No `sleep` to let something happen, no
  "nothing occurred within 200 ms, so it is fine". Wait for the event that
  proves the state, or run the code under test in step with the test.
- **No expected failures and no skipped tests.** A test that cannot pass is
  fixed or removed, with the reason in the pull request.
- **A flaky test is a defect.** It is not answered with a retry or a longer
  wait; the race in the test or in the product is found and removed.
- `tests/DISPOSITION.md` records every expected-output file that was changed
  from the LinuxCNC original, and why. If you change what a test asserts, the
  reasoning goes there.
