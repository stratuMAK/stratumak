// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

// WebSocket protocol coverage: the malformed-message paths, the per-connection
// watch factory, delta encoding, binary watches, and the panic/error containment
// in the push goroutines. Those goroutines run outside net/http's per-request
// recovery, so a panic or an unhandled error there would take the controller
// down rather than just the subscription — which is what these tests pin.
package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/coder/websocket"
)

// testHang bounds a wait for something the server's goroutines are supposed
// to do. A hang guard, not part of any verdict: a passing case spends none of
// it, and a slow host only makes the wait longer.
const testHang = 60 * time.Second

// waitFor polls cond until it holds; cond must be an outcome that, once seen,
// stays (a count reached, a state entered for good).
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testHang)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// goroutineStacks returns the stacks of every goroutine in the process.
func goroutineStacks() []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Split(string(buf[:n]), "\n\n")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// goroutinesIn counts the goroutines with fn anywhere on their stack.
func goroutinesIn(fn string) int {
	count := 0
	for _, g := range goroutineStacks() {
		if strings.Contains(g, fn) {
			count++
		}
	}
	return count
}

// pushLoops counts the running watch push goroutines (pushLoop,
// pushLoopBinary) of every connection in the process. The package's tests run
// one at a time, so once the previous tests' loops have ended
// (waitNoPushLoops) the count is this test's alone.
func pushLoops() int { return goroutinesIn("(*wsConn).pushLoop") }

// goroutineParkedIn reports whether some goroutine is blocked in fn in the
// given state ("[select", "[chan receive", ...): a point the code under test
// cannot leave on its own.
func goroutineParkedIn(fn, state string) bool {
	for _, g := range goroutineStacks() {
		lines := strings.Split(g, "\n")
		if !strings.Contains(lines[0], state) {
			continue
		}
		// The innermost frame outside the runtime is the one that parked:
		// frames are a function line and a file line each.
		for i := 1; i < len(lines); i += 2 {
			if strings.HasPrefix(lines[i], "runtime.") {
				continue
			}
			if strings.Contains(lines[i], fn) {
				return true
			}
			break
		}
	}
	return false
}

// waitNoPushLoops waits until no push loop is running. The loops of a closed
// connection end once its server notices the close, which is after the test
// that closed it has returned.
func waitNoPushLoops(t *testing.T) {
	t.Helper()
	waitFor(t, "the earlier connections' push loops to end", func() bool { return pushLoops() == 0 })
}

// waitClosed waits until ch is closed.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(testHang):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// wsClient dials a watch handler and returns a connection plus a read helper.
type wsClient struct {
	t    *testing.T
	conn *websocket.Conn
	ctx  context.Context
}

func dialWatch(t *testing.T, reg *WatchRegistry) (*wsClient, *WatchHandler) {
	t.Helper()
	return dialWatchWith(t, reg, nil)
}

// dialWatchWith is dialWatch with the handler adjusted before it serves.
func dialWatchWith(t *testing.T, reg *WatchRegistry, adjust func(*WatchHandler)) (*wsClient, *WatchHandler) {
	t.Helper()
	handler := NewWatchHandler(reg)
	handler.SetLogger(quietLogger())
	if adjust != nil {
		adjust(handler)
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	t.Cleanup(cancel)

	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	return &wsClient{t: t, conn: conn, ctx: ctx}, handler
}

func (c *wsClient) send(v interface{}) {
	c.t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		c.t.Fatalf("marshal: %v", err)
	}
	if err := c.conn.Write(c.ctx, websocket.MessageText, data); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

func (c *wsClient) sendRaw(s string) {
	c.t.Helper()
	if err := c.conn.Write(c.ctx, websocket.MessageText, []byte(s)); err != nil {
		c.t.Fatalf("write: %v", err)
	}
}

func (c *wsClient) readText() []byte {
	c.t.Helper()
	_, data, err := c.conn.Read(c.ctx)
	if err != nil {
		c.t.Fatalf("read: %v", err)
	}
	return data
}

// subscribe sends a subscription and reads its acknowledgement: from there
// on every change of the watch reaches the client.
func (c *wsClient) subscribe(sub wsSubscribe) {
	c.t.Helper()
	c.send(sub)
	readAck(c.t, c.ctx, c.conn, sub)
}

// readErrorMessage reads one frame and asserts it is a protocol error.
func (c *wsClient) readErrorMessage() string {
	c.t.Helper()
	var e wsError
	if err := json.Unmarshal(c.readText(), &e); err != nil {
		c.t.Fatalf("unmarshal: %v", err)
	}
	if e.Type != "error" {
		c.t.Fatalf("frame type = %q, want error", e.Type)
	}
	return e.Message
}

// --- CommandsFromAPI ---

func TestCommandsFromAPI(t *testing.T) {
	if got := CommandsFromAPI(nil); got != nil {
		t.Errorf("CommandsFromAPI(nil) = %v, want nil", got)
	}
	if got := CommandsFromAPI(&RegisteredAPI{APIName: "x"}); got != nil {
		t.Errorf("CommandsFromAPI without meta = %v, want nil", got)
	}

	var sawCallbacks unsafe.Pointer
	api := &RegisteredAPI{
		APIName:   "cmds",
		Instance:  "i",
		Callbacks: fakeCallbacks,
		Meta: &APIMeta{
			Name: "cmds",
			Funcs: []FuncMeta{
				{Name: "echo", Dispatch: func(cb unsafe.Pointer, req []byte) ([]byte, error) {
					sawCallbacks = cb
					return req, nil
				}},
				{Name: "boom", Dispatch: func(unsafe.Pointer, []byte) ([]byte, error) {
					return nil, fmt.Errorf("nope")
				}},
				// Not REST-exported / not dispatchable — must be skipped rather
				// than exposed as a command that nil-panics when called.
				{Name: "undispatchable"},
			},
		},
	}

	cmds := CommandsFromAPI(api)
	if len(cmds) != 2 {
		t.Fatalf("got %d commands, want 2: %+v", len(cmds), cmds)
	}
	byName := map[string]CommandFunc{}
	for _, c := range cmds {
		byName[c.Name] = c.Handler
	}
	res, err := byName["echo"](json.RawMessage(`{"a":1}`))
	if err != nil || string(res) != `{"a":1}` {
		t.Errorf("echo = %s, %v", res, err)
	}
	if sawCallbacks != fakeCallbacks {
		t.Error("the command handler did not pass the API's callbacks to dispatch")
	}
	if _, err := byName["boom"](nil); err == nil {
		t.Error("a failing dispatch must propagate its error")
	}
}

// --- Malformed protocol messages ---

func TestWatchRejectsMalformedMessages(t *testing.T) {
	c, _ := dialWatch(t, NewWatchRegistry())

	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"not JSON", `{`, "invalid JSON"},
		{"unknown action", `{"action":"explode"}`, "unknown action"},
		{"bad subscribe", `{"action":"subscribe","rate_ms":"fast"}`, "invalid subscribe message"},
		{"bad unsubscribe", `{"action":"unsubscribe","api":123}`, "invalid unsubscribe message"},
		{"bad call", `{"action":"call","id":"one"}`, "invalid call message"},
	}
	for _, tt := range cases {
		c.sendRaw(tt.raw)
		if msg := c.readErrorMessage(); !strings.Contains(msg, tt.want) {
			t.Errorf("%s: error = %q, want it to mention %q", tt.name, msg, tt.want)
		}
	}

	// The connection must still be usable after all of that — a malformed
	// message drops the message, not the socket.
	c.send(wsSubscribe{Action: "subscribe", API: "nope", Instance: "nope", Func: "nope"})
	if msg := c.readErrorMessage(); !strings.Contains(msg, "unknown API") {
		t.Errorf("error = %q, want it to mention the unknown API", msg)
	}
}

func TestWatchSubscribeUnknownFunc(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{APIName: "a", Instance: "i", Watches: []WatchFuncMeta{{Name: "known"}}})
	c, _ := dialWatch(t, reg)

	c.send(wsSubscribe{Action: "subscribe", API: "a", Instance: "i", Func: "unknown"})
	if msg := c.readErrorMessage(); !strings.Contains(msg, "unknown watch function") {
		t.Errorf("error = %q", msg)
	}
}

func TestWatchCallUnknownAPIAndCommand(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{APIName: "a", Instance: "i", Commands: []CommandMeta{{
		Name: "ok", Handler: func(json.RawMessage) (json.RawMessage, error) { return json.RawMessage(`1`), nil },
	}}})
	c, _ := dialWatch(t, reg)

	c.send(wsCall{Action: "call", API: "missing", Instance: "i", Func: "ok", ID: 1})
	var res wsResult
	if err := json.Unmarshal(c.readText(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// A failed call must come back as a result carrying the ID, not as a bare
	// protocol error — the client correlates responses by ID.
	if res.Type != "result" || res.ID != 1 || !strings.Contains(res.Error, "unknown API") {
		t.Errorf("result = %+v", res)
	}

	c.send(wsCall{Action: "call", API: "a", Instance: "i", Func: "missing", ID: 2})
	if err := json.Unmarshal(c.readText(), &res); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if res.ID != 2 || !strings.Contains(res.Error, "unknown command") {
		t.Errorf("result = %+v", res)
	}
}

// --- Per-connection factory ---

func TestWatchFactorySubscription(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "f",
		Instance: "i",
		Watches: []WatchFuncMeta{
			{
				Name:        "good",
				DefaultRate: 20 * time.Millisecond,
				Factory: func(args json.RawMessage) (WatchFunc, error) {
					// The factory sees the client's args verbatim.
					var a struct {
						Tag string `json:"tag"`
					}
					_ = json.Unmarshal(args, &a)
					n := 0
					return func() (json.RawMessage, error) {
						n++
						return json.Marshal(map[string]interface{}{"tag": a.Tag, "n": n})
					}, nil
				},
			},
			{
				Name:        "bad",
				DefaultRate: 20 * time.Millisecond,
				Factory: func(json.RawMessage) (WatchFunc, error) {
					return nil, fmt.Errorf("names required")
				},
			},
		},
	})
	c, _ := dialWatch(t, reg)

	// A factory that rejects the args must fail the subscription with a
	// message, and must not leave a dangling entry in the connection's subs.
	c.send(wsSubscribe{Action: "subscribe", API: "f", Instance: "i", Func: "bad"})
	if msg := c.readErrorMessage(); !strings.Contains(msg, "names required") {
		t.Errorf("error = %q", msg)
	}

	c.subscribe(wsSubscribe{
		Action: "subscribe", API: "f", Instance: "i", Func: "good",
		RateMS: 20, Args: json.RawMessage(`{"tag":"hello"}`),
	})
	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var data struct {
		Tag string `json:"tag"`
		N   int    `json:"n"`
	}
	if err := json.Unmarshal(up.Data, &data); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if data.Tag != "hello" {
		t.Errorf("the factory did not receive the subscription args: %+v", data)
	}
}

// TestWatchRate pins the poll interval a subscription gets: the client's
// rate, never below the floor, or the watch's default.
func TestWatchRate(t *testing.T) {
	for _, c := range []struct {
		rateMS int
		want   time.Duration
	}{
		{0, time.Second}, {-5, time.Second}, // no rate: the default
		{1, minWatchRate}, {9, minWatchRate}, // below the floor: the floor
		{10, 10 * time.Millisecond}, {250, 250 * time.Millisecond},
	} {
		if got := watchRate(time.Second, c.rateMS); got != c.want {
			t.Errorf("watchRate(1s, %d) = %v, want %v", c.rateMS, got, c.want)
		}
	}
}

// TestWatchRateClamped pins the 10ms floor end to end: a client asking for a
// 0/1ms rate would otherwise spin a ticker fast enough to starve the
// controller.
func TestWatchRateClamped(t *testing.T) {
	var polls atomic.Int64
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "r", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "w", DefaultRate: time.Second,
			Watch: func() (json.RawMessage, error) {
				n := polls.Add(1)
				return json.Marshal(map[string]int64{"n": n})
			},
		}},
	})
	c, _ := dialWatch(t, reg)

	// The span starts before the subscribe, so before the first poll: every
	// poll counted below lies inside it.
	start := time.Now()
	c.subscribe(wsSubscribe{Action: "subscribe", API: "r", Instance: "i", Func: "w", RateMS: 1})
	_ = c.readText() // immediate first poll

	// A ticker never fires faster than its period, so however the host
	// schedules the push loop, the polls in a span are at most the span over
	// the floor, plus the first and one in flight. A missing floor polls at
	// 1 ms, ten times that.
	time.Sleep(120 * time.Millisecond)
	n, elapsed := polls.Load(), time.Since(start)
	if limit := int64(elapsed/minWatchRate) + 2; n > limit {
		t.Errorf("%d polls in %v, at most %d with the %v floor: the rate floor is not being applied",
			n, elapsed, limit, minWatchRate)
	}
}

// TestNextTickRefusesACancelledSubscription: with a tick and the cancel both
// pending, select may take the tick; the push loop must still not go on to
// watch(), whose module an unload may have destroyed by then. Both are
// pending before the call, so each round asks the question; without the
// check a round passes with probability 1/2.
func TestNextTickRefusesACancelledSubscription(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	tick := make(chan time.Time, 1)
	for i := 0; i < 1000; i++ {
		select {
		case tick <- time.Time{}:
		default: // still there from a round that took the cancel
		}
		if nextTick(ctx, tick) {
			t.Fatalf("round %d: nextTick allowed a poll for a cancelled subscription", i)
		}
	}

	// A standing subscription polls at its tick.
	tick = make(chan time.Time, 1)
	tick <- time.Time{}
	if !nextTick(context.Background(), tick) {
		t.Error("nextTick refused the tick of a standing subscription")
	}
}

// --- Delta encoding ---

func TestDeltaEncode(t *testing.T) {
	c := &wsConn{}
	var prev map[string]json.RawMessage

	// First message is always the full snapshot — the client has no baseline.
	full := json.RawMessage(`{"a":1,"b":2}`)
	if got := c.deltaEncode(full, &prev); string(got) != string(full) {
		t.Errorf("first deltaEncode = %s, want the full snapshot", got)
	}

	// Unchanged → nil, so pushLoop skips the send entirely.
	if got := c.deltaEncode(json.RawMessage(`{"a":1,"b":2}`), &prev); got != nil {
		t.Errorf("unchanged deltaEncode = %s, want nil", got)
	}

	// Only the changed key travels.
	got := c.deltaEncode(json.RawMessage(`{"a":1,"b":3}`), &prev)
	var delta map[string]int
	if err := json.Unmarshal(got, &delta); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(delta) != 1 || delta["b"] != 3 {
		t.Errorf("delta = %v, want only b", delta)
	}

	// A new key counts as changed. (json.Unmarshal merges into a non-nil map,
	// so this must decode into a fresh one.)
	got = c.deltaEncode(json.RawMessage(`{"a":1,"b":3,"c":9}`), &prev)
	var delta2 map[string]int
	if err := json.Unmarshal(got, &delta2); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(delta2) != 1 || delta2["c"] != 9 {
		t.Errorf("delta = %v, want only c", delta2)
	}

	// Unparsable input falls back to sending the payload whole rather than
	// dropping the update.
	raw := json.RawMessage(`[1,2,3]`)
	if got := c.deltaEncode(raw, &prev); string(got) != string(raw) {
		t.Errorf("non-object deltaEncode = %s, want it passed through", got)
	}
}

func TestWatchDeltaSubscriptionSendsOnlyChanges(t *testing.T) {
	var b atomic.Int64
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "d", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "w", DefaultRate: 15 * time.Millisecond, Delta: true,
			Watch: func() (json.RawMessage, error) {
				return json.Marshal(map[string]int64{"a": 1, "b": b.Load()})
			},
		}},
	})
	c, _ := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "d", Instance: "i", Func: "w", RateMS: 15})

	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var first map[string]int64
	if err := json.Unmarshal(up.Data, &first); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if len(first) != 2 {
		t.Fatalf("first update = %v, want the full snapshot", first)
	}

	// Change one key: the next update must carry only that key.
	b.Store(7)
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	var second map[string]int64
	if err := json.Unmarshal(up.Data, &second); err != nil {
		t.Fatalf("unmarshal data: %v", err)
	}
	if len(second) != 1 || second["b"] != 7 {
		t.Errorf("second update = %v, want only the changed key", second)
	}
}

// --- Binary watches ---

func TestBinaryWatchFramesAndGenerationDedup(t *testing.T) {
	var gen atomic.Uint64
	var calls atomic.Int64
	gen.Store(1)

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "bin", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "samples", DefaultRate: 15 * time.Millisecond,
			BinaryWatch: func() ([]byte, uint64, error) {
				n := calls.Add(1)
				g := gen.Load()
				if g == 0 {
					return nil, 0, fmt.Errorf("no capture yet")
				}
				return []byte{byte(n)}, g, nil
			},
		}},
	})
	c, _ := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "bin", Instance: "i", Func: "samples", RateMS: 15})

	typ, data, err := c.conn.Read(c.ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if typ != websocket.MessageBinary {
		t.Fatalf("frame type = %v, want binary", typ)
	}
	// Frame format is funcName + NUL + payload so a client can demux several
	// binary subscriptions on one socket.
	prefix := append([]byte("samples"), 0)
	if !strings.HasPrefix(string(data), string(prefix)) {
		t.Fatalf("frame %q does not start with the func-name prefix", data)
	}
	if len(data) != len(prefix)+1 {
		t.Errorf("frame length = %d, want prefix + 1 payload byte", len(data))
	}

	// While the generation is unchanged nothing more is sent; bumping it
	// produces the next frame.
	gen.Store(2)
	if _, _, err := c.conn.Read(c.ctx); err != nil {
		t.Fatalf("no frame after the generation changed: %v", err)
	}
}

// TestBinaryResubscribeDropsSupersededFrame: a binary watch subscription
// that is superseded while its watch call is in flight must not write that
// frame after the new subscription's acknowledgement. The old loop is held
// inside its call until the new ack has been read; the end of the stream is
// made by unregistering the instance (joins every loop, superseded ones
// included) and a subscribe the server then refuses.
func TestBinaryResubscribeDropsSupersededFrame(t *testing.T) {
	var calls atomic.Int64
	entered := make(chan struct{})
	gate := make(chan struct{})

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "bin", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "samples", DefaultRate: time.Millisecond,
			BinaryWatch: func() ([]byte, uint64, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-gate
					return []byte("old"), 1, nil
				}
				return []byte("new"), 2, nil
			},
		}},
	})
	c, _ := dialWatch(t, reg)
	sub := wsSubscribe{Action: "subscribe", API: "bin", Instance: "i", Func: "samples", RateMS: 1}

	c.subscribe(sub)
	waitClosed(t, entered, "the first subscription's watch call")
	c.subscribe(sub) // the old loop is still inside its call: the ack comes first
	close(gate)

	reg.UnregisterByInstance("i")
	c.send(sub)
	for {
		typ, data, err := c.conn.Read(c.ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		if typ == websocket.MessageText {
			var e wsError
			if err := json.Unmarshal(data, &e); err != nil {
				t.Fatalf("unmarshal %s: %v", data, err)
			}
			if e.Type != "error" {
				t.Fatalf("frame %s, want only binary frames and the refusal", data)
			}
			return
		}
		if strings.HasSuffix(string(data), "old") {
			t.Fatal("the superseded subscription's frame arrived after the new acknowledgement")
		}
	}
}

// --- Failure containment in the push goroutines ---

// TestPushLoopSurvivesWatchPanic covers the N2 recover(): the push goroutine is
// spawned by handleSubscribe, outside net/http's per-request recovery, so a
// panic inside a generated/cgo watch function would otherwise kill the process.
func TestPushLoopSurvivesWatchPanic(t *testing.T) {
	var exploded sync.Once
	boom := make(chan struct{})
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "p", Instance: "i",
		Watches: []WatchFuncMeta{
			{Name: "boom", DefaultRate: 15 * time.Millisecond,
				Watch: func() (json.RawMessage, error) { exploded.Do(func() { close(boom) }); panic("watch exploded") }},
			{Name: "fine", DefaultRate: 15 * time.Millisecond,
				Watch: func() (json.RawMessage, error) { return json.RawMessage(`{"ok":1}`), nil }},
		},
	})
	c, _ := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "p", Instance: "i", Func: "boom", RateMS: 15})
	waitClosed(t, boom, "the watch to panic")

	// The panicking subscription is dropped, but the connection lives on and
	// other subscriptions keep working.
	c.subscribe(wsSubscribe{Action: "subscribe", API: "p", Instance: "i", Func: "fine", RateMS: 15})
	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if up.Func != "fine" {
		t.Errorf("update func = %q, want fine", up.Func)
	}
}

func TestPushLoopSurvivesBinaryWatchPanic(t *testing.T) {
	var exploded sync.Once
	boom := make(chan struct{})
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "pb", Instance: "i",
		Watches: []WatchFuncMeta{
			{Name: "boom", DefaultRate: 15 * time.Millisecond,
				BinaryWatch: func() ([]byte, uint64, error) {
					exploded.Do(func() { close(boom) })
					panic("binary watch exploded")
				}},
			{Name: "fine", DefaultRate: 15 * time.Millisecond,
				Watch: func() (json.RawMessage, error) { return json.RawMessage(`{"ok":1}`), nil }},
		},
	})
	c, _ := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "pb", Instance: "i", Func: "boom", RateMS: 15})
	waitClosed(t, boom, "the binary watch to panic")

	c.subscribe(wsSubscribe{Action: "subscribe", API: "pb", Instance: "i", Func: "fine", RateMS: 15})
	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if up.Func != "fine" {
		t.Errorf("update func = %q, want fine", up.Func)
	}
}

// TestPushLoopRetriesAfterWatchError verifies a watch error is transient: the
// subscription must recover rather than be silently dropped, since a watch can
// legitimately fail while a module is mid-reload.
func TestPushLoopRetriesAfterWatchError(t *testing.T) {
	var failing atomic.Bool
	failing.Store(true)
	var n, failed atomic.Int64

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "e", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "w", DefaultRate: 15 * time.Millisecond,
			Watch: func() (json.RawMessage, error) {
				if failing.Load() {
					failed.Add(1)
					return nil, fmt.Errorf("temporarily unavailable")
				}
				return json.Marshal(map[string]int64{"n": n.Add(1)})
			},
		}},
	})
	c, _ := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "e", Instance: "i", Func: "w", RateMS: 15})
	// The subscription has failed several polls before the watch recovers:
	// what comes next is the retry after errors, not a first success.
	waitFor(t, "three failed polls", func() bool { return failed.Load() >= 3 })
	failing.Store(false)

	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if up.Func != "w" {
		t.Errorf("update = %+v", up)
	}
}

// smallSendBuffers pins the send buffer of every accepted connection at 64 KB,
// so a large write blocks on a client that does not read.
type smallSendBuffers struct{ net.Listener }

func (l smallSendBuffers) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		err = c.(*net.TCPConn).SetWriteBuffer(64 << 10)
	}
	return c, err
}

// TestUnsubscribeMidWriteKeepsConnection: a subscription cancelled while its
// update is being written must not take the connection down. coder/websocket
// closes the whole connection when a write's context ends mid-write, so the
// write may not run on the subscription's context -- an unsubscribe, a
// resubscribe (halshow does one per watch list change) or an instance unload
// would drop every other subscription on the socket with it.
func TestUnsubscribeMidWriteKeepsConnection(t *testing.T) {
	// 1 MB through sockets whose buffers are pinned at 64 KB (which also turns
	// off the kernel's autotuning; the kernel at most doubles them): with the
	// client not reading, the server's write of it blocks, and stays blocked
	// until the client reads.
	big := json.RawMessage(`{"s":"` + strings.Repeat("x", 1<<20) + `"}`)
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "m", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "big", DefaultRate: time.Hour,
			Watch: func() (json.RawMessage, error) { return big, nil },
		}},
	})
	handler := NewWatchHandler(reg)
	handler.SetLogger(quietLogger())
	// No keepalive in the way: a ping cannot go out while the big write
	// holds the connection, and a client that reads it late is no dead peer.
	handler.pingInterval = time.Hour
	srv := httptest.NewUnstartedServer(handler)
	srv.Listener = smallSendBuffers{srv.Listener}
	srv.Start()
	t.Cleanup(srv.Close)

	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	t.Cleanup(cancel)
	dialer := &net.Dialer{}
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				c, err := dialer.DialContext(ctx, network, addr)
				if err == nil {
					err = c.(*net.TCPConn).SetReadBuffer(64 << 10)
				}
				return c, err
			},
		}},
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	conn.SetReadLimit(2 << 20)
	c := &wsClient{t: t, conn: conn, ctx: ctx}

	c.subscribe(wsSubscribe{Action: "subscribe", API: "m", Instance: "i", Func: "big"})
	waitFor(t, "the update's write to block on the unread client", func() bool {
		for _, g := range goroutineStacks() {
			if strings.Contains(g, "(*wsConn).writeUpdate") && strings.Contains(strings.SplitN(g, "\n", 2)[0], "[IO wait") {
				return true
			}
		}
		return false
	})

	// Unsubscribed while the write is in progress: the server takes the
	// subscription out (and cancels it) before the write can finish.
	c.send(wsUnsubscribe{Action: "unsubscribe", API: "m", Instance: "i", Func: "big"})
	waitFor(t, "the server to take the subscription out", func() bool {
		reg.mu.Lock()
		defer reg.mu.Unlock()
		return len(reg.subs["i"]) == 0
	})

	// The write finishes, and the connection is still there: a request
	// after it is answered.
	if got := len(c.readText()); got < len(big) {
		t.Fatalf("update of %d bytes, want the whole %d", got, len(big))
	}
	c.send(wsSubscribe{Action: "subscribe", API: "m", Instance: "i", Func: "nope"})
	if msg := c.readErrorMessage(); msg == "" {
		t.Fatal("no answer after the unsubscribe: the connection is gone")
	}
}

// TestPushLoopSkipsNilData covers a watch that has nothing new: it must skip the
// tick rather than push an empty frame.
func TestPushLoopSkipsNilData(t *testing.T) {
	var ready atomic.Bool
	var nilPolls atomic.Int64
	newReg := func() *WatchRegistry {
		reg := NewWatchRegistry()
		reg.Register(&WatchAPI{
			APIName: "n", Instance: "i",
			Watches: []WatchFuncMeta{{
				Name: "w", DefaultRate: 15 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					if !ready.Load() {
						nilPolls.Add(1)
						return nil, nil
					}
					return json.RawMessage(`{"v":1}`), nil
				},
			}},
		})
		return reg
	}

	c, _ := dialWatch(t, newReg())
	c.subscribe(wsSubscribe{Action: "subscribe", API: "n", Instance: "i", Func: "w", RateMS: 15})
	// The first poll and two ticks have answered nil; the loop polls one
	// after the other, so whatever the first two would have pushed is
	// written before the third is called. A subscribe to a function that
	// does not exist is answered with an error after that: it has to be the
	// first frame.
	waitFor(t, "three nil polls", func() bool { return nilPolls.Load() >= 3 })
	c.send(wsSubscribe{Action: "subscribe", API: "n", Instance: "i", Func: "nope"})
	var first wsUpdate
	if err := json.Unmarshal(c.readText(), &first); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if first.Type != "error" {
		t.Fatalf("first frame = %+v, want the error: a nil watch result was pushed to the client", first)
	}

	ready.Store(true)
	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if up.Func != "w" {
		t.Errorf("update = %+v", up)
	}
}

// TestWatchHandlerCloseEndsConnections covers the shutdown path: Close cancels
// the handler context so every connection's read/push goroutines exit instead
// of lingering while modules are destroyed.
func TestWatchHandlerCloseEndsConnections(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "c", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "w", DefaultRate: 15 * time.Millisecond,
			Watch: func() (json.RawMessage, error) {
				return json.Marshal(map[string]int64{"t": time.Now().UnixNano()})
			},
		}},
	})
	c, handler := dialWatch(t, reg)

	c.subscribe(wsSubscribe{Action: "subscribe", API: "c", Instance: "i", Func: "w", RateMS: 15})

	handler.Close()

	// Reading must now fail (the server side has gone away) within a bounded
	// time rather than hanging.
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()
	deadline := time.Now().Add(testHang)
	for {
		if _, _, err := c.conn.Read(ctx); err != nil {
			return // expected
		}
		if time.Now().After(deadline) {
			t.Fatal("the connection kept delivering updates after Close()")
		}
	}
}

// --- The subscribe acknowledgement ---

// TestSubscribeAckEveryEventAfterIt: an event watch (a cursor per subscriber,
// placed when the subscription is set up, as the error channel's drain does)
// delivers every event published after the client has the acknowledgement --
// the guarantee a client needs before it triggers what it waits to hear of.
func TestSubscribeAckEveryEventAfterIt(t *testing.T) {
	var mu sync.Mutex
	var events []string
	publish := func(e string) {
		mu.Lock()
		events = append(events, e)
		mu.Unlock()
	}
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName: "ev", Instance: "i",
		Watches: []WatchFuncMeta{{
			Name: "get_events", DefaultRate: 15 * time.Millisecond, Events: true,
			Factory: func(json.RawMessage) (WatchFunc, error) {
				mu.Lock()
				cursor := len(events)
				mu.Unlock()
				return func() (json.RawMessage, error) {
					mu.Lock()
					defer mu.Unlock()
					if cursor == len(events) {
						return nil, nil
					}
					out := events[cursor:]
					cursor = len(events)
					return json.Marshal(out)
				}, nil
			},
		}},
	})
	publish("before")
	c, _ := dialWatch(t, reg)
	c.subscribe(wsSubscribe{Action: "subscribe", API: "ev", Instance: "i", Func: "get_events"})
	publish("after")

	var up wsUpdate
	if err := json.Unmarshal(c.readText(), &up); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if up.Type != "update" || string(up.Data) != `["after"]` {
		t.Fatalf("first frame after the acknowledgement %+v, want the event published after it", up)
	}
}

// TestRefusedSubscribeNamesIt: a subscribe that is not put in place is
// answered with an error naming it, so a client waiting for its
// acknowledgement learns it will not come.
func TestRefusedSubscribeNamesIt(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{APIName: "a", Instance: "i", Watches: []WatchFuncMeta{{
		Name: "w", DefaultRate: 15 * time.Millisecond,
		Watch: func() (json.RawMessage, error) { return json.RawMessage(`1`), nil },
	}}})
	c, _ := dialWatch(t, reg)
	for _, sub := range []wsSubscribe{
		{Action: "subscribe", API: "nope", Instance: "i", Func: "w"},
		{Action: "subscribe", API: "a", Instance: "i", Func: "nope"},
	} {
		c.send(sub)
		var e wsError
		if err := json.Unmarshal(c.readText(), &e); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if e.Type != "error" || e.API != sub.API || e.Instance != sub.Instance || e.Func != sub.Func {
			t.Errorf("refusal of %s/%s/%s: %+v", sub.API, sub.Instance, sub.Func, e)
		}
	}
	// A subscribe that does not decode (rate_ms not an integer) is refused by
	// name too, so a client waiting on it is answered.
	c.sendRaw(`{"action":"subscribe","api":"a","instance":"i","func":"w","rate_ms":33.3}`)
	var e wsError
	if err := json.Unmarshal(c.readText(), &e); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if e.Type != "error" || e.API != "a" || e.Instance != "i" || e.Func != "w" ||
		!strings.Contains(e.Message, "invalid subscribe message") {
		t.Errorf("refusal of an undecodable subscribe: %+v", e)
	}
}
