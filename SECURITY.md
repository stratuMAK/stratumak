# Security

## Reporting a problem

Report a security problem privately, not in a public issue or discussion: on
the repository's **Security** tab, choose **Report a vulnerability**. The
report is visible only to the maintainers.

Say which version or commit is affected, what an attacker can do, and how to
reproduce it. You will get an answer, and credit in the fix if you want it.

## What to know before you report

- **The control interface has no authentication yet.** The REST and WebSocket
  interface trusts its network and belongs on loopback or an isolated machine
  network. That anyone who reaches the port can command the machine is known
  and documented in the [README](README.md#status); it is not a new finding. A
  way to reach the interface from outside such a network is one.
- **stratuMAK is not a safety component.** Protection of people is the job of
  certified hardware independent of this software — see
  [docs/dev/SAFETY_BOUNDARY.md](docs/dev/SAFETY_BOUNDARY.md). A software fault
  that moves a machine unexpectedly is still a serious bug; report it as a
  normal issue unless it can be triggered by an attacker.

Fixes are made on `main` and released with the next version. Older versions
are not maintained separately.
