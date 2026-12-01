"""Shared driver for the pnptask integration scenarios (phase 7, D27).

pnptask has no GMI surface at all — its whole interface is HAL pins (D12) — so
a scenario driver is a program that writes the job handshake pins, waits, and
reads the outcome pins back. That is what this module is: pin access, the two
handshakes worth writing once (a job, an edge-triggered request), and the
report format the `expected` files are compared against.

Pins are reached over the halcmd REST API rather than by forking `halcmd`:
a fork costs tens of milliseconds per pin, and these scenarios read whole pin
trees in loops. `snapshot()` fetches every pin of a component in one request
-- one request, not one servo cycle's sample: pins that must be ordered are
read by separate requests (see Machine.await_job). The
wire protocol lives in the GENERATED client (gmi.halcmd_client, from
src/gmi/idl/halcmd.gmi — D27's "the generated GMI REST client"), so a change
to the IDL updates this suite together with every other consumer.

Usage from a scenario driver (pnpdrv.sh's `pnp_run` puts this directory on
PYTHONPATH)::

    import pnpdrv

    m = pnpdrv.Machine()
    m.wait_ready()
    m.fill_tray(10, step=0)
    m.run_job(10, 20)
    pnpdrv.check(m.get("proc.20.has-material"), "the press holds the part")
    pnpdrv.done()
"""

import os
import sys
import urllib.error

import gmi
import stmak_test
from gmi.halcmd_client import APIError, HalcmdClient

# The component names of the sim config. Scenario drivers name pins relative to
# the task ("error-id") or to a sim instance ("0.gripper.miss-count"); the full
# HAL names are assembled here so a renamed instance is one edit.
TASK = "pnp.task"
SIM = "pnp.sim"

# A job is real motion at simulated-machine speeds: the longest ones here (a
# swap, or a probing pass across a tray) take a few seconds. The ceiling only
# bounds the failure — a wait returns as soon as the handshake completes — and
# it honours STMAK_TEST_TIMEOUT_SCALE like every other deadline in the suite.
JOB_TIMEOUT = 60.0

# Request pins are held, and start-job is held low before a job, until the
# module has acted on them: its sync pin names the servo cycle of the input
# sample its outputs were computed from, so a sync past the cycle at a write
# says the write was seen -- the module's own time, not seconds, which a loaded
# host stretches past any margin. A pulse the loop never saw is a test that
# hangs waiting for its effect.


def _after(a, b):
    """Whether cycle count a is after b, wrap-safe."""
    return 0 < (a - b) % 2**32 < 2**31

# The log lines updateManualGrip writes when it judges a manual close (§8.1).
# The verdict is a record, not a pin, so the server log is where it becomes
# observable — see Machine.wait_manual_judged.
_JUDGED_MARKERS = ("held record restored", "held record is gone")


class Error(Exception):
    """A driver-level failure: a bad pin name, a machine that never answered."""


# ─── report format ───────────────────────────────────────────────────────────
#
# Each scenario prints one PASS line per assertion and "ALL OK" at the end;
# ../shared-checkresult accepts a result with no FAIL line that ends in
# "ALL OK". The lines are the record of what actually ran: a scenario that dies
# halfway prints fewer of them, and the last one names the step it got to.

_checks = 0


def log_text(path="server.log"):
    """The server log so far, for the checks that are about what was reported.

    Some of what a scenario asserts is a message that must NOT appear: a fault
    logged for something the machine did not do is still a fault the operator
    has to interpret.
    """
    try:
        with open(path, errors="replace") as f:
            return f.read()
    except OSError:
        return ""


def check(cond, label, detail=None):
    """Assert `cond`, reporting it as one PASS line. Raises on failure."""
    global _checks
    if cond:
        _checks += 1
        print("PASS %s" % label)
        sys.stdout.flush()
        return
    msg = "FAIL %s" % label
    if detail is not None:
        msg += " (%s)" % (detail() if callable(detail) else detail)
    print(msg)
    sys.stdout.flush()
    raise AssertionError(msg)


def check_eq(actual, expected, label):
    """check() for a value, with the mismatch in the failure message."""
    check(actual == expected, label,
          lambda: "expected %r, got %r" % (expected, actual))


# The warning the module logs when its control loop changed an output or sent a
# motion command on a wake only its idle wake caused (control.noteIdleWork):
# something it acts on has no wake source and came up to 100 ms late. Nothing
# else shows that -- the scenario still passes, only slower -- so every
# scenario ends on it.
_IDLE_WORK = "acted on an idle wake"


def done():
    """Close the report. Refuses to sign off on a scenario that asserted
    nothing, or whose server (pnp_start's log) reported work on an idle wake."""
    if _checks == 0:
        raise Error("scenario made no assertions")
    log = os.environ.get("PNP_LOG", "server.log")
    text = log_text(log)
    if not text:
        raise Error("no server log %r to check for idle-wake work" % log)
    hits = [l for l in text.splitlines() if _IDLE_WORK in l]
    check(not hits, "the control loop did no work that waited for its idle wake",
          lambda: "%d in %s, the first: %s" % (len(hits), log, hits[0]))
    print("ALL OK")
    sys.stdout.flush()


# ─── pin access ──────────────────────────────────────────────────────────────

_client = None


def _halcmd():
    """The generated halcmd REST client, created on first use (the server may
    not be up when this module is imported)."""
    global _client
    if _client is None:
        _client = HalcmdClient(gmi.rest_url(), timeout=10)
    return _client


def _decode(info):
    """Turn a PinInfo's string value into a Python value of the pin's type."""
    value, typ = info.value, info.type
    if typ == "bit":
        return value == "TRUE"
    if typ == "float":
        return float(value)
    return int(value)


def raw_get(name):
    """Read one HAL pin by its full name."""
    try:
        return _decode(_halcmd().get_pin(name))
    except APIError as e:
        raise Error("reading pin %s: %s" % (name, e)) from e


def raw_set(name, value):
    """Write one HAL pin by its full name."""
    if isinstance(value, bool):
        value = "1" if value else "0"
    try:
        _halcmd().set_pin(name, str(value))
    except APIError as e:
        raise Error("writing pin %s: %s" % (name, e)) from e


def wait_raw(name, value, desc, timeout=None):
    """Wait for a HAL pin, by its full name, to read `value`."""
    return stmak_test.wait_until(lambda: raw_get(name) == value, desc,
                                 timeout=timeout,
                                 detail=lambda: "%s is %r" % (name, raw_get(name)))


def raw_snapshot(pattern):
    """Read every pin matching a glob, as one request: {name: value}.

    Not one servo cycle's sample -- see Machine.snapshot."""
    return {p.name: _decode(p) for p in _halcmd().list_pins(pattern)}


# ─── the machine ─────────────────────────────────────────────────────────────


class Machine:
    """The pnptask instance of the sim config, and the sim behind it."""

    def __init__(self):
        # How many manual-close judgements this machine has waited out; see
        # wait_manual_judged.
        self._judged = 0
        self._job_cycle = 0

    # ── naming ──

    def pin(self, name):
        """Full HAL name of a task pin ("error-id" -> "pnp.task.error-id")."""
        return "%s.%s" % (TASK, name)

    def sim_pin(self, name):
        """Full HAL name of a sim pin ("0.gripper.stuck")."""
        return "%s.%s" % (SIM, name)

    # ── raw access ──

    def get(self, name):
        return raw_get(self.pin(name))

    def set(self, name, value):
        raw_set(self.pin(name), value)

    def sim_get(self, name):
        return raw_get(self.sim_pin(name))

    def sim_set(self, name, value):
        raw_set(self.sim_pin(name), value)

    def snapshot(self):
        """Every task pin in one listing, keyed without the instance prefix.

        One request, but not one servo cycle: the servo thread runs on while
        the listing is read, so two pins of it can come from different cycles.
        A check that needs one pin ordered after another reads them by
        separate requests, in that order (see await_job).
        """
        pre = TASK + "."
        return {k[len(pre):]: v for k, v in raw_snapshot(TASK + ".*").items()}

    # ── waiting ──

    def wait(self, pred, desc, timeout=None):
        """Poll a predicate over a fresh pin snapshot until it holds."""
        return stmak_test.wait_until(lambda: pred(self.snapshot()), desc,
                                     timeout=timeout, interval=0.02,
                                     detail=lambda: self._state())

    def wait_position(self, picker, x, y, tol=0.5, timeout=None):
        """Wait for a picker to arrive at a taught position.

        picker.N.pos-x/pos-y report where the picker is (feedback + offset,
        D21), which is the frame stations and tray corners are taught in — so
        these compare directly against INI coordinates.
        """
        px, py = "picker.%d.pos-x" % picker, "picker.%d.pos-y" % picker
        return self.wait(
            lambda s: abs(s[px] - x) <= tol and abs(s[py] - y) <= tol,
            "picker %d to reach (%g, %g)" % (picker, x, y), timeout=timeout)

    def scene_grants(self):
        """How often the scene lock has been taken so far, counted in the
        servo thread (pnptask.hal)."""
        return raw_get("pnp.scene.grants.count")

    def xy_stands_still(self, n=30):
        """Whether X and Y stay commanded at rest for n module cycles from
        now, judged in every servo cycle (pnptask.hal counts the rises of
        "X or Y commanded to move"), not from two position samples.

        The count is read first, then the moving level: anything moving when
        the count was read has stopped by the second read (or the level says
        so), and any motion after that is a rise the count gains. Returns
        (still, why).
        """
        starts = raw_get("pnp.xy.starts.count")
        if raw_get("pnp.xy.moving.out"):
            return False, "X/Y is moving at the start of the window"
        self.cycles(n)
        now = raw_get("pnp.xy.starts.count")
        if now != starts:
            return False, "X/Y started to move %d time(s) within %d cycles" % (now - starts, n)
        return True, ""

    def wait_still(self, timeout=None):
        """Wait for the machine to come to rest, and for the module to have
        published the position it rests at.

        At rest is motion's own verdict -- in position, no jog running -- not
        two equal position samples, which a servo thread that did not run
        between them produces too. One module cycle afterwards the picker
        position pins describe the resting machine.
        """
        stmak_test.wait_until(
            lambda: raw_get("pnp.mot.motion.in-position")
            and not raw_get("pnp.mot.motion.jog-is-active"),
            "the machine to come to rest", timeout=timeout)
        self.sampled()

    def cycles(self, n=5):
        """Let n control cycles of the module pass, each on a newer sample.

        Only for assertions whose subject is that *nothing* happened — an
        ignored jog pin, a machine that stays off. There is no event to wait
        for in those, so the wait is the module's own time, and the test says
        why.
        """
        for _ in range(n):
            self.sampled()

    def sampled(self):
        """Wait until the module has acted on every input written before this:
        sync past the cycle the function had counted at the call."""
        c0 = self.get("cycle")
        self.wait(lambda s: _after(s["sync"], c0), "the module to sample")

    def wait_manual_judged(self, log="server.log"):
        """Wait for the module to judge a manual close; return its verdict.

        §8.1: a manual close over a retained record is judged once the gripper
        feedback has settled — pick-settle-time later, in the control loop. The
        verdict is a record, not a pin, but the module LOGS it ("held record
        restored" / "held record is gone"), so the wait polls the server log
        for one more verdict line than this Machine has already waited out and
        returns that verdict's marker. The caller checks it is the one it
        expects: a wrong verdict is a failure that names it, not a wait that
        accepts it and leaves a later check to find the consequence.
        """
        self._judged += 1
        want = self._judged
        verdicts = []

        def _seen():
            try:
                with open(log, errors="replace") as f:
                    lines = f.readlines()
            except OSError:
                return False
            verdicts[:] = [m for line in lines for m in _JUDGED_MARKERS if m in line]
            return len(verdicts) >= want

        stmak_test.wait_until(_seen, "manual close %d to be judged (%s)" % (want, log),
                              interval=0.05)
        return verdicts[want - 1]

    def _state(self):
        """The pins a failing wait wants named — the machine in one line."""
        try:
            s = self.snapshot()
        except Exception as e:  # a broken diagnostic must not mask the timeout
            return "state unavailable: %s" % e
        return ("busy=%s start-job=%s error=%s error-id=%s homed=%s machine-is-on=%s"
                % (s.get("busy"), s.get("start-job"), s.get("error"),
                   s.get("error-id"), s.get("homed"), s.get("machine-is-on")))

    def wait_ready(self, timeout=60.0):
        """Wait for stmakd to serve REST and for pnptask to enable the machine.

        machine-on is held high in the HAL file, so machine-is-on going high is
        the module having resolved its motion stack, pushed the configuration
        and completed the enable handshake — the first moment a job can be
        commanded. The REST connection is retried rather than required, because
        this is called against a server that is still starting up.
        """
        def _up():
            try:
                return self.get("machine-is-on")
            except (urllib.error.URLError, OSError, Error, APIError):
                return False

        return stmak_test.wait_until(_up, "the pnptask machine to come up",
                                     timeout=timeout, interval=0.05)

    def wait_idle(self, timeout=None):
        """Wait for the module to be idle: busy low."""
        return self.wait(lambda s: not s["busy"],
                         "the module to go idle",
                         timeout=JOB_TIMEOUT if timeout is None else timeout)

    # ── the hand (see pnptask.hal) ──

    def joint_pos(self, joint):
        """A joint's commanded position, in machine units."""
        return raw_get("pnp.mot.joint.%d.motor-pos-cmd" % joint)

    def hand_hold(self, joint, pos):
        """Put a hand on a joint: hold it at pos whatever motion commands.

        The amps being off is what makes this physically honest -- an operator
        can push any de-energised axis, including out past a soft limit.
        """
        raw_set("pnp.hand.%d.in1" % joint, pos)
        raw_set("pnp.hand.%d.sel" % joint, True)

    def hand_release(self, joint):
        """Let go. The axis stays where the hand left it."""
        raw_set("pnp.hand.%d.sel" % joint, False)

    # ── requests ──

    def pulse(self, name):
        """Drive an edge-triggered request pin high, then low again, each for
        as long as it takes the module to sample it.

        home, error-reset, set-full/set-empty and the manual picker pins are
        rising edges primed against their startup state (D26). The pin has to
        go back low afterwards or the next request would not be an edge.
        """
        self.set(name, True)
        self.sampled()
        self.set(name, False)
        self.sampled()

    def start_job(self, origin, dest, step=0, deadzone=0):
        """Raise the start-job handshake. Does not wait — see await_job.

        start-job goes low first, until the module has seen the low, so the
        high is an edge. The parameters are written before it: the cycle
        function latches them from the sample its edge is in (§4.4).
        """
        self.set("start-job", False)
        self.sampled()
        self.set("origin-id", origin)
        self.set("dest-id", dest)
        self.set("process-step", step)
        if deadzone is not None:   # None: a HAL signal drives the pin
            self.set("deadzone-select", deadzone)
        self.set("start-job", True)
        self._job_cycle = self.get("cycle")

    def await_job(self, timeout=None):
        """Wait for the job start_job asked for to end, drop start-job as a PLC
        would, and return its error id.

        A job the module refuses at once raises busy for a few milliseconds,
        too short to poll for. What a poller can see instead is the module
        past the request -- sync after the cycle at the raise, so the edge was
        sampled and, if accepted, busy rose in that run -- and then busy low.
        The two are read in that order, by separate requests: a pin listing
        is not one servo cycle's sample (the servo thread runs on while it is
        read, and busy is listed before sync), so busy from the same listing
        could predate the acceptance. Read after sync showed the edge taken,
        busy low means the job is over. busy falls with the outcome (§4.4),
        so the error id read after it describes this job.
        """
        c0 = self._job_cycle

        def done():
            return _after(self.get("sync"), c0) and not self.get("busy")

        stmak_test.wait_until(done, "the job to complete",
                              timeout=JOB_TIMEOUT if timeout is None else timeout,
                              interval=0.02, detail=self._state)
        self.set("start-job", False)
        return self.get("error-id")

    def run_job(self, origin, dest, step=0, deadzone=0, timeout=None):
        """Command one job and return its error id (0 = it worked)."""
        self.start_job(origin, dest, step=step, deadzone=deadzone)
        return self.await_job(timeout=timeout)

    def clear_error(self):
        """Pulse error-reset and wait for the latch to actually clear."""
        self.pulse("error-reset")
        self.wait(lambda s: not s["error"] and s["error-id"] == 0,
                  "the error latch to clear")

    # ── telling the module what the world holds ──

    def fill_tray(self, station, step=0):
        """Declare every slot of a tray station occupied at `step` (D8).

        The step goes on the *tray's* own pin, not the job request pin: the
        tray's step says what it holds and stays put, while process-step says
        what one job carries and moves from job to job.
        """
        self.set("tray.%d.step" % station, step)
        self.pulse("tray.%d.set-full" % station)
        self.wait(lambda s: s["tray.%d.avail" % station],
                  "tray %d to report itself stocked" % station)

    # ── the simulated field devices (pnpsim) ──

    def miss(self, gripper, count):
        """Make the gripper's next `count` closes grip nothing (-1 = all).

        pnpsim reloads its schedule on a *change* of miss-count, in the servo
        thread. Two writes can land in one servo cycle, so a 0 written before
        the same count again may never be seen and the reload never happen;
        and a count equal to the one already requested is no change at all.
        So the schedule is read back (miss-left) after every write, and the
        same count is re-armed through 0 -- each step waited for, not assumed.
        """
        req = "%d.gripper.miss-count" % gripper
        left = "%d.gripper.miss-left" % gripper

        def arm(n):
            self.sim_set(req, n)
            stmak_test.wait_until(lambda: self.sim_get(left) == n,
                                  "gripper %d's miss schedule to load %d" % (gripper, n),
                                  interval=0.01)

        if count != 0 and self.sim_get(req) == count and self.sim_get(left) != count:
            arm(0)
        arm(count)

    def holding(self, gripper):
        """Whether the simulated gripper physically holds a part."""
        return self.sim_get("%d.gripper.holding" % gripper)

    def wait_gripper(self, gripper, holding, timeout=None):
        """Wait for a gripper to finish opening or closing.

        The close command and the feedback that answers it are a settle time
        apart — that is the whole point of simulating a gripper rather than
        looping the command back — so a picker's close output going low is not
        yet a part released.
        """
        return stmak_test.wait_until(
            lambda: self.holding(gripper) == holding,
            "gripper %d to %s" % (gripper, "grip" if holding else "let go"),
            timeout=timeout, interval=0.02)

    def stick_gripper(self, gripper, stuck=True):
        """Freeze a gripper's feedback: it never actuates."""
        self.sim_set("%d.gripper.stuck" % gripper, stuck)

    def stick_fixture(self, fixture, stuck=True):
        """Freeze a fixture's released feedback: it never answers."""
        self.sim_set("%d.fixture.stuck" % fixture, stuck)

    def set_busy(self, station, busy=True):
        """Drive a process station's busy input (D15)."""
        self.set("proc.%d.busy" % station, busy)

    def reset_sim(self):
        """Put every injectable fault back to "the machine works"."""
        for i in (0, 1):
            self.miss(i, 0)
            self.stick_gripper(i, False)
            self.stick_fixture(i, False)
        for s in (20, 21):
            self.set_busy(s, False)
