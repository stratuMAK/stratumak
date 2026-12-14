# Contributing to stratuMAK

Contributions are welcome: bug reports, fixes, new components and drivers,
documentation, and tests on real machines. This page says how a change gets
from your tree into `main`.

Two documents go with it:

- [docs/dev/ARCHITECTURE.md](docs/dev/ARCHITECTURE.md) — how the system is put
  together and where the code lives. Read this first.
- [docs/dev/CODING_RULES.md](docs/dev/CODING_RULES.md) — which language to
  use where, and the rules the tools do not check for you.

## Before you start

- **Questions and ideas** go to
  [GitHub Discussions](https://github.com/stratuMAK/stratumak/discussions).
- **Bugs** go to [GitHub Issues](https://github.com/stratuMAK/stratumak/issues).
  Say what you did, what happened, what you expected, and the version or
  commit.
- **For anything larger than a fix, open a discussion before you write code.**
  A change to an API, to the real-time path or to the architecture should be
  agreed on first, so that your work is not turned down for a reason that was
  known beforehand. Section 13 of the architecture document lists places where
  work is wanted.
- **Security problems** are reported privately, not in a public issue — see
  [SECURITY.md](SECURITY.md).

## Building and checking your change

The build is described in the [README](README.md#building). These are the
gates CI runs on every pull request. Run the ones that concern your change
before you push:

| Your change touches | Run |
|---|---|
| Go code | `make -C src stmak-check` (vet, unit tests, lint, format, `go.mod` check) |
| C on the real-time path, a driver, a `.comp` | `make -C src rt-effects-check` |
| Shell scripts, C in general, a new program in `bin/` | `scripts/check-static` |
| A web application | `scripts/check-webapps.sh` |
| Machine behaviour | the tests under `tests/` that cover it, with `scripts/runtests tests/<dir>` |
| Packaging (`debian/`) | `scripts/package-gate.sh` |

CI builds with warnings as errors (`./configure --enable-werror`), with gcc
and with clang. A pull request is merged only with CI green.

## What a pull request needs

- **One topic.** A fix and an unrelated cleanup are two pull requests.
- **A test that would have caught it.** Every fix comes with a test that fails
  without the fix. Every new behaviour comes with a test that shows it. Tests
  must not depend on timing — see the coding rules.
- **A description that states what is different afterwards** and why, in plain
  sentences. Name what you tested and what you did not.
- **A changelog entry** in `debian/changelog` if a user or integrator will
  notice the change. Mark a change that alters existing behaviour with
  `BEHAVIOR CHANGE`.
- **Documentation** in the same pull request if the change alters what the
  manual or a design document says.
- **A hardware test** — see the next section.
- **Signed-off commits** — see [Licence and sign-off](#licence-and-sign-off).

Pull requests are squashed into one commit on merge. The title becomes the
commit subject, so write it as the existing history does: the area, a colon,
and what is now true.

```
ethercat: data-ok pin, the working counter checked every cycle
task: send the estop request before the state says estop
```

## Tested on a machine

stratuMAK moves real machines. The simulator and the test suite catch much,
but not what a drive, a bus or a mechanical axis does.

**A change that can affect a running machine must have run on real hardware**
before it is merged — by you, or by a tester you arranged. State in the pull
request:

- which machine or test rig (kind of machine, drives, fieldbus),
- what was run on it,
- who ran it, if not you.

If you have no hardware for the change, say so in the pull request and ask in
Discussions; someone with a matching machine may test it.

The reviewer may waive the hardware test for a minor change. Changes that
cannot reach a running machine — documentation, tests, CI — do not need one.

stratuMAK is not a safety component. A test on a machine is done with the
machine's own safety equipment in working order; see
[docs/dev/SAFETY_BOUNDARY.md](docs/dev/SAFETY_BOUNDARY.md).

## Review

Every change is reviewed before it is merged, the maintainer's own included.
Expect the review to look at:

- whether the change is correct in the fault paths, not only when all goes
  well (abort, E-stop, a bus that drops, shutdown),
- who starts and who stops every thread or goroutine it adds,
- whether it keeps the real-time rules,
- whether it is the clean solution or a workaround,
- whether the tests prove what the description claims.

Review comments are about the code. If you disagree with one, say why; a good
argument wins.

## Licence and sign-off

stratuMAK is free software under two licences, and the split is deliberate:

- **LGPL** for the interface a module is built against: the headers in
  `src/stmak/pkg/cmodule/`, the GMI library headers in `src/gmi/lib/`, and the
  HAL and RTAPI headers. The intent is that an integrator can build a
  machine-specific module against them. The exact terms for such modules are
  still being clarified; until they are written down here, the header of each
  file is what counts.
- **GPL version 2** for everything else, so that improvements to stratuMAK
  itself come back to everyone. Some parts are "version 2 only", others
  "version 2 or later": code ported from LinuxCNC or other sources keeps the
  terms of what it was ported from.

The header of each file names its licence. **Your contribution comes under the
licence of the file it changes.** A new file carries a copyright line and a
licence line like its neighbours; a new interface header is LGPL, anything
else is GPL. You keep the copyright on what you write.

In the Go server (`src/stmak`) and the web applications the licence line is an
SPDX tag, `SPDX-License-Identifier: GPL-2.0-only` or `GPL-2.0-or-later`, and
all files of one directory carry the same one. A new file takes the tag of its
directory; `scripts/check-static` checks both. A new directory is
`GPL-2.0-or-later` unless its code is ported from a "version 2 only" source —
say in the pull request what it derives from.

Every commit must carry a sign-off line:

```
Signed-off-by: Your Name <you@example.org>
```

`git commit -s` adds it. With that line you certify the
[Developer Certificate of Origin](https://developercertificate.org/): that you
wrote the change or otherwise have the right to submit it under the file's
licence. Use your real name. There is no separate contributor agreement to
sign.

If you contribute as part of your job, make sure your employer agrees.

## Contributions made with AI tools

stratuMAK itself is developed with heavy use of AI tools, and you may use them
too. The rules are the same as for any other change:

- You say so. A commit made with substantial help of an AI tool names the
  tool in a trailer, either the `Co-Authored-By:` line the tool adds itself or
  `Assisted-by: <tool>`. The sign-off of such a commit is read together with
  that line.
- You sign off the commit, so you answer for its origin and its content.
- You understand every line you submit and can explain it in review.
- You have run the gates and the tests yourself. A tool's claim that
  something works is not a test.

## Who decides

stratuMAK is maintained by Sascha Ittner, who reviews and merges pull requests
today. The aim is a group of maintainers. A maintainer is appointed from the
people who have contributed over time and shown good judgement in their
changes and reviews; there is no shortcut to it and no fixed number of
contributions that earns it.
