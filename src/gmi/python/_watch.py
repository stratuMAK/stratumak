"""gmi._watch — shared resilient WebSocket watch client.

One daemon thread per client running a private asyncio loop. Provides what the
per-module WS code used to lack (review findings GP-2/GP-3): connect retry at
startup (the server may not be accepting yet), automatic reconnect + resubscribe
with backoff after a drop, per-message decode/callback tolerance (a malformed
frame or a raising consumer callback must not kill the channel), fire-and-forget
calls whose failures are logged instead of vanishing in a discarded future, and
a stop() that actually tears down the task, socket and loop.

Used by ErrorChannel, MessageList and PositionLogger. Stat is REST-only and has
no WebSocket (frozen-snapshot poll semantics, finding GP-7).
"""

from __future__ import annotations

import asyncio
import json
import sys
import threading
from typing import Any, Callable, Optional

try:
    import websockets
except ImportError:
    websockets = None

from gmi import ws_url


class WatchClient:
    """Resilient subscribe-and-receive WebSocket client.

    ``subscribe`` is the subscription message without the ``action`` key; it is
    re-sent after every (re)connect. ``on_update(func, data)`` runs on the loop
    thread for every update frame; exceptions in it are logged, never fatal.
    ``on_connect(client)``, if set, is awaited after every connect, before the
    subscribe is sent — use it to re-issue server-side setup calls (e.g.
    start_logger, clear_logger): the server handles a connection's frames in
    order, so they take effect before the subscription's first poll.

    A subscribe is successful when the server acknowledges it (a "subscribed"
    frame naming it): from then on every change of the watch reaches the
    client — for an event watch, every event published after it. Until then
    the client is not connected, whatever the socket says. A subscribe the
    server refuses (an "error" frame naming it) leaves it not connected,
    ``refusal`` says why (until the next acknowledgement), and the client
    reconnects and tries again with backoff (the API may not be registered
    yet): a refusal does not end a wait for the acknowledgement.
    """

    _RECONNECT_MAX_DELAY = 5.0

    # Keepalive: detect a dead or half-open connection quickly. websockets'
    # defaults are ping_interval=ping_timeout=20 s, so a server that dies
    # ungracefully — or a close frame that never arrives — is not noticed for
    # 20–40 s, during which a controller HMI silently shows stale data and the
    # reconnect never starts. Ping every 5 s / fail after 5 s bounds detection
    # to ~10 s. open/close timeouts keep a stalled connect or teardown from
    # blocking the reconnect loop for the library's 10 s defaults.
    _PING_INTERVAL = 5.0
    _PING_TIMEOUT = 5.0
    _OPEN_TIMEOUT = 5.0
    _CLOSE_TIMEOUT = 2.0

    def __init__(self, name: str, subscribe: dict,
                 on_update: Callable[[Optional[str], Any], None]):
        self._name = name
        self._subscribe = dict(subscribe, action="subscribe")
        self._on_update = on_update
        self.on_connect = None  # optional async callable(client)
        self._loop = None
        self._ws = None
        # Set while the server has acknowledged the subscribe on the
        # current socket.
        self._connected = threading.Event()
        # The last refusal since the last acknowledgement.
        self.refusal = None
        self._stopping = False
        self._announced_down = False
        self._next_id = 1
        self._thread = None
        self._task = None  # the _main task, so stop() can cancel it

    def start(self, wait: float = 5.0) -> bool:
        """Start the background thread; block up to ``wait`` for the server
        to acknowledge the subscribe (refusals in between are retried).
        Returns whether it was acknowledged. Without one the client keeps
        retrying behind the scenes, so a slow server degrades to late
        delivery, not a dead channel; a caller that needs every message from
        here on checks the result (``refusal`` says why, if refused)."""
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()
        return self.wait_subscribed(wait)

    def wait_subscribed(self, timeout: Optional[float] = None) -> bool:
        """Wait up to ``timeout`` for the server to acknowledge the subscribe;
        report whether the subscription is acknowledged."""
        self._connected.wait(timeout=timeout)
        return self.connected

    @property
    def connected(self) -> bool:
        """The server has acknowledged the subscription on the current socket."""
        return self._connected.is_set() and self._ws is not None

    def _run(self):
        self._loop = asyncio.new_event_loop()
        asyncio.set_event_loop(self._loop)
        try:
            self._loop.run_until_complete(self._main())
        except asyncio.CancelledError:
            pass  # stop() cancelled _main at an uncatchable point; clean exit
        except Exception as e:
            print(f"gmi.{self._name}: watch thread died: {e}", file=sys.stderr)
        finally:
            # Retire whatever is still pending (a _shutdown parked on its own
            # ws.close() when _main returned first) BEFORE closing the loop:
            # loop.close() on a pending task prints "Task was destroyed but it
            # is pending!" on stderr at every otherwise-clean exit.
            try:
                pending = [t for t in asyncio.all_tasks(self._loop)
                           if not t.done()]
                for t in pending:
                    t.cancel()
                if pending:
                    self._loop.run_until_complete(
                        asyncio.gather(*pending, return_exceptions=True))
            finally:
                self._loop.close()

    async def _main(self):
        self._task = asyncio.current_task()
        self._backoff = 0.25
        while not self._stopping:
            try:
                self._ws = await websockets.connect(
                    ws_url(),
                    ping_interval=self._PING_INTERVAL,
                    ping_timeout=self._PING_TIMEOUT,
                    open_timeout=self._OPEN_TIMEOUT,
                    close_timeout=self._CLOSE_TIMEOUT,
                )
                if self.on_connect is not None:
                    await self.on_connect(self)
                await self._ws.send(json.dumps(self._subscribe))
                await self._recv_loop()
                # recv loop only returns on server-closed socket; fall through
                # to reconnect.
                raise ConnectionError("connection closed by server")
            except asyncio.CancelledError:
                return
            except Exception as e:
                if not self._stopping and not self._announced_down:
                    print(f"gmi.{self._name}: connection lost/unavailable "
                          f"({e}); retrying", file=sys.stderr)
                    self._announced_down = True
            finally:
                # What was acknowledged was on this socket.
                self._connected.clear()
                ws, self._ws = self._ws, None
                if ws is not None:
                    try:
                        await ws.close()
                    except (Exception, asyncio.CancelledError):
                        # CancelledError must be caught HERE too: stop()'s
                        # task.cancel() landing while we await this close
                        # raises it inside the finally, where it would replace
                        # the pending exception and escape _main past every
                        # except clause — the unhandled-in-thread traceback
                        # this client exists to avoid. _stopping is already
                        # set, so the loop exits right below.
                        pass
            if self._stopping:
                return
            # The only await outside the try/except above: stop() cancels this
            # task to wake it out of the backoff, so handle the cancellation
            # here too rather than letting it escape as an unhandled-in-thread
            # traceback.
            try:
                await asyncio.sleep(self._backoff)
            except asyncio.CancelledError:
                return
            self._backoff = min(self._backoff * 2, self._RECONNECT_MAX_DELAY)

    async def _recv_loop(self):
        async for raw in self._ws:
            try:
                msg = json.loads(raw)
            except ValueError:
                print(f"gmi.{self._name}: dropping undecodable frame",
                      file=sys.stderr)
                continue
            mtype = msg.get("type")
            if mtype == "subscribed" and self._names_mine(msg):
                await self._acknowledged()
            elif mtype == "update":
                try:
                    self._on_update(msg.get("func"), msg.get("data"))
                except Exception as e:
                    # A consumer callback must never kill the channel.
                    print(f"gmi.{self._name}: update handler error: {e}",
                          file=sys.stderr)
            elif mtype == "error":
                print(f"gmi.{self._name}: server error: {msg}", file=sys.stderr)
                if self._names_mine(msg):
                    self.refusal = msg.get("message")
                    # Not subscribed on this socket: start over (backoff).
                    raise ConnectionError(f"subscribe refused: {self.refusal}")
            # "result" frames of fire-and-forget calls carry no payload the
            # callers wait for; errors arrive as type "error" above.

    def _names_mine(self, msg: dict) -> bool:
        """Whether a subscribed/error frame is about this client's subscribe."""
        sub = self._subscribe
        return all(msg.get(k) == sub.get(k) for k in ("api", "instance", "func"))

    async def _acknowledged(self):
        """The server has the subscription in place: count as connected."""
        if self._announced_down:
            print(f"gmi.{self._name}: reconnected", file=sys.stderr)
        self._announced_down = False
        self._backoff = 0.25
        self.refusal = None
        self._connected.set()

    # ─── Fire-and-forget calls ───

    async def acall(self, api: str, instance: str, func: str, args=None):
        """Send a call frame on the current socket (loop thread only)."""
        if self._ws is None:
            raise ConnectionError("not connected")
        call_id = self._next_id
        self._next_id += 1
        msg = {"action": "call", "api": api, "instance": instance,
               "func": func, "id": call_id}
        if args:
            msg["args"] = args
        await self._ws.send(json.dumps(msg))

    def call(self, api: str, instance: str, func: str, args=None):
        """Queue a call from any thread. Failures are logged, not raised —
        but never silently discarded (finding GP-3/C-11)."""
        loop = self._loop
        if loop is None or not loop.is_running():
            print(f"gmi.{self._name}: dropped call {func} (channel not running)",
                  file=sys.stderr)
            return
        fut = asyncio.run_coroutine_threadsafe(
            self.acall(api, instance, func, args), loop)
        fut.add_done_callback(
            lambda f, func=func: self._log_call_result(func, f))

    def _log_call_result(self, func, fut):
        try:
            fut.result()
        except Exception as e:
            print(f"gmi.{self._name}: call {func} failed: {e}", file=sys.stderr)

    # ─── Teardown ───

    def stop(self, final_call: Optional[tuple] = None, timeout: float = 2.0):
        """Stop the client. ``final_call`` = (api, instance, func, args) is
        delivered best-effort before the socket closes (e.g. stop_logger).

        The thread join is the authoritative barrier, not the scheduled
        coroutine's future: ``_shutdown`` closes the socket, which ends the recv
        loop and returns ``_main``, which stops (and closes) the event loop. A
        stopped loop can no longer run the cross-thread callback that resolves
        the ``run_coroutine_threadsafe`` future, so waiting on ``fut.result``
        blocked for the full ``timeout`` on every clean shutdown — the ~2 s
        per-client stall that made AXIS take ~5 s to exit. We fire _shutdown and
        wait on the thread instead, which the loop's own exit drives promptly.
        """
        self._stopping = True
        loop = self._loop
        if loop is not None and loop.is_running():
            # Fire-and-forget: scheduling is thread-safe; we deliberately do not
            # wait on the returned future (see docstring). _shutdown cancels
            # _main, so a client parked in reconnect backoff also wakes at once.
            try:
                asyncio.run_coroutine_threadsafe(
                    self._shutdown(final_call), loop)
            except RuntimeError:
                pass  # loop stopped between the check and the schedule
        if self._thread is not None:
            self._thread.join(timeout)

    async def _shutdown(self, final_call):
        if final_call is not None and self._ws is not None:
            try:
                await self.acall(*final_call)
            except Exception as e:
                print(f"gmi.{self._name}: final call failed: {e}",
                      file=sys.stderr)
        ws, self._ws = self._ws, None
        if ws is not None:
            try:
                await ws.close()
            except Exception:
                pass
        # Wake _main out of a recv or a backoff sleep so the thread exits now
        # rather than after the current wait; its CancelledError handler returns
        # cleanly.
        task = self._task
        if task is not None:
            task.cancel()
