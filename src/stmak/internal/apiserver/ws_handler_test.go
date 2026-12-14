// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package apiserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// TestWatchSubscribeReceivesUpdates verifies that subscribing to a watch function
// produces periodic update messages.
func TestWatchSubscribeReceivesUpdates(t *testing.T) {
	var counter int32

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{
			{
				Name:        "get_counter",
				DefaultRate: 50 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					v := atomic.AddInt32(&counter, 1)
					return json.Marshal(map[string]int32{"value": v})
				},
			},
		},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Subscribe
	sub := wsSubscribe{
		Action:   "subscribe",
		API:      "test",
		Instance: "default",
		Func:     "get_counter",
		RateMS:   50,
	}
	subData, _ := json.Marshal(sub)
	if err := conn.Write(ctx, websocket.MessageText, subData); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	readAck(t, ctx, conn, sub)

	// Read at least 3 updates
	for i := 0; i < 3; i++ {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read update %d: %v", i, err)
		}

		var update wsUpdate
		if err := json.Unmarshal(data, &update); err != nil {
			t.Fatalf("unmarshal update %d: %v", i, err)
		}

		if update.Type != "update" {
			t.Fatalf("expected type=update, got %q", update.Type)
		}
		if update.API != "test" {
			t.Fatalf("expected api=test, got %q", update.API)
		}
		if update.Func != "get_counter" {
			t.Fatalf("expected func=get_counter, got %q", update.Func)
		}

		var result map[string]int32
		if err := json.Unmarshal(update.Data, &result); err != nil {
			t.Fatalf("unmarshal data %d: %v", i, err)
		}
		if result["value"] <= 0 {
			t.Fatalf("expected positive counter, got %d", result["value"])
		}
	}
}

// TestWatchKeepaliveClosesDeadPeer: a peer that stops processing frames (app
// wedged, cable pulled behind a NAT that keeps ACKing) must be detected and
// closed by the server's ping loop — otherwise change-driven watch pushes
// appear delivered forever and the client renders frozen values as live.
// A client that never Reads stands in for the dead peer: coder/websocket only
// answers pings inside Read, so the pong never arrives.
func TestWatchKeepaliveClosesDeadPeer(t *testing.T) {
	handler := NewWatchHandler(NewWatchRegistry())
	handler.pingInterval, handler.pingTimeout = 30*time.Millisecond, 50*time.Millisecond
	// The connection slot is held for exactly as long as the server serves
	// the connection: its release is the server's close, seen from the
	// server side.
	handler.wsLimit = newWSLimiter(4)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.CloseNow() }()

	// Do not Read: a Read would answer the pings. The server has to close the
	// connection on its own (its slot is released), and then our first Read
	// finds it closed -- not a read that runs into its own deadline, which
	// would fail as well and prove nothing.
	waitFor(t, "the server to take the connection", func() bool { return handler.wsLimit.count() == 1 })
	waitFor(t, "the server to close the unresponsive peer", func() bool { return handler.wsLimit.count() == 0 })
	readCtx, readCancel := context.WithTimeout(context.Background(), testHang)
	defer readCancel()
	_, _, err = conn.Read(readCtx)
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("read after the server's close = %v, want the closed connection", err)
	}
}

// TestWatchKeepaliveKeepsLivePeer: the inverse guard — a peer that reads (and
// therefore pongs) must survive many ping intervals and still get service.
func TestWatchKeepaliveKeepsLivePeer(t *testing.T) {
	// The value must keep changing: pushes are change-driven, and this test
	// needs a continuous stream to prove the connection survives the pinger.
	var counter int32
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{{
			Name:        "get_value",
			DefaultRate: 20 * time.Millisecond,
			Watch: func() (json.RawMessage, error) {
				v := atomic.AddInt32(&counter, 1)
				return json.Marshal(map[string]int32{"value": v})
			},
		}},
	})
	handler := NewWatchHandler(reg)
	// Pings every 20 ms; the timeout is generous, since a live peer on a
	// loaded host answers late but answers -- detecting a short timeout is
	// TestWatchKeepaliveClosesDeadPeer's job.
	handler.pingInterval, handler.pingTimeout = 20*time.Millisecond, testHang
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	sub, _ := json.Marshal(wsSubscribe{
		Action: "subscribe", API: "test", Instance: "default",
		Func: "get_value", RateMS: 20,
	})
	if err := conn.Write(ctx, websocket.MessageText, sub); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}

	// 25 updates: the push loop's ticker cannot fire faster than its 20 ms,
	// so they span at least ~480 ms -- some twenty ping intervals, however the
	// host schedules. Pongs are answered inside Read, so the connection must
	// stay up the whole time.
	for reads := 0; reads < 25; reads++ {
		if _, _, err := conn.Read(ctx); err != nil {
			t.Fatalf("connection died after %d reads despite a live reader: %v", reads, err)
		}
	}
}

// TestWatchCommandCall verifies that command calls over WebSocket work.
func TestWatchCommandCall(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Commands: []CommandMeta{
			{
				Name: "echo",
				Handler: func(req json.RawMessage) (json.RawMessage, error) {
					return req, nil
				},
			},
			{
				Name: "fail",
				Handler: func(req json.RawMessage) (json.RawMessage, error) {
					return nil, fmt.Errorf("intentional error")
				},
			},
		},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Call echo
	call := wsCall{
		Action:   "call",
		API:      "test",
		Instance: "default",
		Func:     "echo",
		ID:       42,
		Args:     json.RawMessage(`{"hello":"world"}`),
	}
	callData, _ := json.Marshal(call)
	if err := conn.Write(ctx, websocket.MessageText, callData); err != nil {
		t.Fatalf("write call: %v", err)
	}

	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read result: %v", err)
	}

	var result wsResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	if result.Type != "result" {
		t.Fatalf("expected type=result, got %q", result.Type)
	}
	if result.ID != 42 {
		t.Fatalf("expected id=42, got %d", result.ID)
	}
	if result.Error != "" {
		t.Fatalf("unexpected error: %s", result.Error)
	}
	if string(result.Data) != `{"hello":"world"}` {
		t.Fatalf("expected echo data, got %s", string(result.Data))
	}

	// Call fail
	failCall := wsCall{
		Action:   "call",
		API:      "test",
		Instance: "default",
		Func:     "fail",
		ID:       99,
		Args:     json.RawMessage(`{}`),
	}
	failData, _ := json.Marshal(failCall)
	if err := conn.Write(ctx, websocket.MessageText, failData); err != nil {
		t.Fatalf("write fail call: %v", err)
	}

	_, data, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read fail result: %v", err)
	}

	var failResult wsResult
	if err := json.Unmarshal(data, &failResult); err != nil {
		t.Fatalf("unmarshal fail result: %v", err)
	}
	if failResult.Error != "intentional error" {
		t.Fatalf("expected error 'intentional error', got %q", failResult.Error)
	}
}

// TestWatchUnsubscribe verifies that unsubscribing stops updates.
func TestWatchUnsubscribe(t *testing.T) {
	waitNoPushLoops(t)
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{
			{
				Name:        "fast",
				DefaultRate: 20 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					return json.Marshal(map[string]bool{"ok": true})
				},
			},
		},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Subscribe
	sub := wsSubscribe{Action: "subscribe", API: "test", Instance: "default", Func: "fast", RateMS: 20}
	subData, _ := json.Marshal(sub)
	if err := conn.Write(ctx, websocket.MessageText, subData); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	readAck(t, ctx, conn, sub)

	// Read one update
	_, _, err = conn.Read(ctx)
	if err != nil {
		t.Fatalf("read first update: %v", err)
	}

	// Unsubscribe
	unsub := wsUnsubscribe{Action: "unsubscribe", API: "test", Instance: "default", Func: "fast"}
	unsubData, _ := json.Marshal(unsub)
	if err := conn.Write(ctx, websocket.MessageText, unsubData); err != nil {
		t.Fatalf("write unsubscribe: %v", err)
	}

	// The subscription's push loop ends: nothing is left that could send
	// another update. (One already written when the unsubscribe arrived may
	// still be on its way; that is not what unsubscribing promises.)
	waitFor(t, "the unsubscribed push loop to end", func() bool { return pushLoops() == 0 })
}

// TestWatchServerIntegration verifies the watch endpoint works on a full Server.
func TestWatchServerIntegration(t *testing.T) {
	registry := NewRegistry()
	s := NewServer(registry, "localhost:0")

	watchReg := NewWatchRegistry()
	watchReg.Register(&WatchAPI{
		APIName:  "demo",
		Instance: "default",
		Watches: []WatchFuncMeta{
			{
				Name:        "get_status",
				DefaultRate: 50 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					return json.Marshal(map[string]string{"status": "ok"})
				},
			},
		},
	})
	s.AddWatchEndpoint(watchReg)

	// Start server
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()

	// Connect to the watch endpoint
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/v1/watch"
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Subscribe
	sub := wsSubscribe{Action: "subscribe", API: "demo", Instance: "default", Func: "get_status", RateMS: 50}
	subData, _ := json.Marshal(sub)
	if err := conn.Write(ctx, websocket.MessageText, subData); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	readAck(t, ctx, conn, sub)

	// Read one update
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	var update wsUpdate
	if err := json.Unmarshal(data, &update); err != nil {
		t.Fatalf("unmarshal update: %v", err)
	}
	if update.Type != "update" || update.Func != "get_status" {
		t.Fatalf("unexpected update: %+v", update)
	}
}

// TestWatchConcurrentSubscriptions verifies multiple subscriptions on one connection.
func TestWatchConcurrentSubscriptions(t *testing.T) {
	var fastCounter, slowCounter atomic.Int64

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{
			{
				Name:        "fast",
				DefaultRate: 30 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					n := fastCounter.Add(1)
					return json.Marshal(map[string]int64{"seq": n})
				},
			},
			{
				Name:        "slow",
				DefaultRate: 100 * time.Millisecond,
				Watch: func() (json.RawMessage, error) {
					n := slowCounter.Add(1)
					return json.Marshal(map[string]int64{"seq": n})
				},
			},
		},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Subscribe to both
	for _, fn := range []string{"fast", "slow"} {
		sub := wsSubscribe{Action: "subscribe", API: "test", Instance: "default", Func: fn, RateMS: 30}
		subData, _ := json.Marshal(sub)
		if err := conn.Write(ctx, websocket.MessageText, subData); err != nil {
			t.Fatalf("write subscribe %s: %v", fn, err)
		}
	}

	// Both subscriptions deliver on the one connection: read until each has
	// (the context is a hang guard, not a collection window).
	counts := map[string]int{}
	readCtx, readCancel := context.WithTimeout(ctx, testHang)
	defer readCancel()
	for counts["fast"] < 2 || counts["slow"] < 1 {
		_, data, err := conn.Read(readCtx)
		if err != nil {
			t.Fatalf("read with fast=%d slow=%d updates so far: %v", counts["fast"], counts["slow"], err)
		}
		var update wsUpdate
		if err := json.Unmarshal(data, &update); err != nil {
			t.Fatalf("unmarshal update: %v", err)
		}
		if update.Type == "update" { // not the acknowledgements, which name the func too
			counts[update.Func]++
		}
	}
	t.Logf("received: fast=%d slow=%d", counts["fast"], counts["slow"])
}

// TestWatchResubscribeNoStaleSnapshot verifies that rapidly re-subscribing to
// the same watch function (as the halshow UI does when items are added to the
// watch list) never delivers a stale first-poll snapshot from a superseded
// subscription AFTER the newest subscription's snapshot.
//
// Regression test: previously the immediate first-poll send in pushLoop did not
// check the subscription's context, so a cancelled goroutine could still emit
// its initial (older, smaller) snapshot, which could arrive after — and clobber
// — the newest snapshot on the client. In the UI this made a newly-added watch
// item appear with no value/type until a page reload.
func TestWatchResubscribeNoStaleSnapshot(t *testing.T) {
	const generations = 8

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{
			{
				Name: "items",
				// Long rate so the ticker never fires — only first polls matter.
				DefaultRate: 10 * time.Second,
				Factory: func(args json.RawMessage) (WatchFunc, error) {
					var a struct {
						Gen int `json:"gen"`
					}
					_ = json.Unmarshal(args, &a)
					first := true
					return func() (json.RawMessage, error) {
						if first {
							first = false
							// Deterministically drive the race: newer generations
							// wake FIRST, older ones LAST. Without the ctx guard on
							// the first-poll send, the oldest (smallest) snapshot
							// would therefore be written last and clobber the
							// newest on the client.
							time.Sleep(time.Duration(generations-a.Gen) * 40 * time.Millisecond)
						}
						return json.Marshal(map[string]int{"gen": a.Gen})
					}, nil
				},
			},
		},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()

	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	// Fire generations subscribes back-to-back, each with an increasing gen.
	for gen := 1; gen <= generations; gen++ {
		sub := wsSubscribe{
			Action: "subscribe", API: "test", Instance: "default", Func: "items",
			Args: json.RawMessage(fmt.Sprintf(`{"gen":%d}`, gen)),
		}
		subData, _ := json.Marshal(sub)
		if err := conn.Write(ctx, websocket.MessageText, subData); err != nil {
			t.Fatalf("write subscribe gen=%d: %v", gen, err)
		}
	}

	// The LAST snapshot that arrives must be the newest generation — a stale
	// one arriving last would clobber the UI. The end of the stream is made,
	// not waited for: once the newest has come, unregistering the instance
	// joins every push loop, superseded ones included, and the error the
	// server answers a subscribe for the gone instance with is written after
	// anything they wrote.
	// The k-th acknowledgement is generation k's (subscribes are answered in
	// order); from it on no update of an older generation may arrive.
	lastGen, acks, marked := -1, 0, false
	read := func() {
		t.Helper()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		var update wsUpdate
		if err := json.Unmarshal(data, &update); err != nil {
			t.Fatalf("unmarshal update: %v", err)
		}
		if update.Type == "error" {
			marked = true
			return
		}
		if update.Type == "subscribed" {
			acks++ // a generation's acknowledgement, among the updates
			return
		}
		var payload struct {
			Gen int `json:"gen"`
		}
		if err := json.Unmarshal(update.Data, &payload); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		if payload.Gen < acks {
			t.Fatalf("update of gen %d after the acknowledgement of gen %d", payload.Gen, acks)
		}
		lastGen = payload.Gen
	}
	for lastGen != generations {
		read()
	}
	reg.UnregisterByInstance("default")
	marker, _ := json.Marshal(wsSubscribe{Action: "subscribe", API: "test", Instance: "default", Func: "items"})
	if err := conn.Write(ctx, websocket.MessageText, marker); err != nil {
		t.Fatalf("write marker subscribe: %v", err)
	}
	for !marked {
		read()
	}

	if lastGen != generations {
		t.Fatalf("last snapshot gen=%d, want %d (stale snapshot from a "+
			"superseded subscription clobbered the newest)", lastGen, generations)
	}
}

// TestWatchOriginCheck is the N1 regression: with the secure default (empty
// originPatterns) a cross-origin WebSocket handshake must be rejected, so a
// malicious page in the operator's browser cannot open the watch socket and
// issue `call` commands. Setting originPatterns to "*" re-allows any origin.
func TestWatchOriginCheck(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{APIName: "test", Instance: "default"})

	dialCrossOrigin := func(url string) error {
		ctx, cancel := context.WithTimeout(context.Background(), testHang)
		defer cancel()
		conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
			HTTPHeader: map[string][]string{"Origin": {"http://evil.example"}},
		})
		if err == nil {
			_ = conn.Close(websocket.StatusNormalClosure, "")
		}
		return err
	}

	// Secure default: cross-origin rejected.
	h1 := NewWatchHandler(reg)
	srv1 := httptest.NewServer(h1)
	defer srv1.Close()
	if err := dialCrossOrigin("ws" + strings.TrimPrefix(srv1.URL, "http")); err == nil {
		t.Error("cross-origin handshake accepted with default (same-origin) policy; want rejection")
	}

	// Opt-in "*": cross-origin allowed.
	h2 := NewWatchHandler(reg)
	h2.originPatterns = []string{"*"}
	srv2 := httptest.NewServer(h2)
	defer srv2.Close()
	if err := dialCrossOrigin("ws" + strings.TrimPrefix(srv2.URL, "http")); err != nil {
		t.Errorf("cross-origin handshake rejected with wildcard policy: %v", err)
	}
}

// UnregisterByInstance must remove every watch API for an instance (and only
// that instance) so a module's watch registration does not survive its unload
// and Destroy (which frees the pins the WatchAPI closures capture).
func TestWatchRegistryUnregisterByInstance(t *testing.T) {
	r := NewWatchRegistry()
	r.Register(&WatchAPI{APIName: "haljson", Instance: "panel"})
	r.Register(&WatchAPI{APIName: "other", Instance: "panel"})
	r.Register(&WatchAPI{APIName: "haljson", Instance: "keep"})

	if n := r.UnregisterByInstance("panel"); n != 2 {
		t.Errorf("removed %d; want 2", n)
	}
	if r.Get("haljson", "panel") != nil || r.Get("other", "panel") != nil {
		t.Error("panel watch APIs still resolvable after unregister")
	}
	if r.Get("haljson", "keep") == nil {
		t.Error("unrelated instance was removed")
	}
	if got := len(r.All()); got != 1 {
		t.Errorf("registry has %d APIs; want 1", got)
	}
	// Unregistering an absent instance is a no-op.
	if n := r.UnregisterByInstance("nope"); n != 0 {
		t.Errorf("removed %d for absent instance; want 0", n)
	}
}

// Unregistering an instance must not just starve new subscribes — the push
// loops already running against it keep calling the module's callbacks, and
// the caller's next step is destroying that module. When
// UnregisterByInstance returns, every loop must have exited.
func TestWatchUnregisterByInstanceDrainsRunningLoops(t *testing.T) {
	waitNoPushLoops(t)
	var calls int32
	// inside counts the callbacks running; returned is set the moment
	// UnregisterByInstance has returned, and late counts the callbacks that
	// started after that.
	var inside, late int32
	var returned atomic.Bool

	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "ladder",
		Instance: "cl",
		Watches: []WatchFuncMeta{{
			Name:        "watch_state",
			DefaultRate: 10 * time.Millisecond,
			Watch: func() (json.RawMessage, error) {
				atomic.AddInt32(&inside, 1)
				defer atomic.AddInt32(&inside, -1)
				if returned.Load() {
					atomic.AddInt32(&late, 1)
				}
				v := atomic.AddInt32(&calls, 1)
				return json.Marshal(map[string]int32{"v": v})
			},
		}},
	})

	handler := NewWatchHandler(reg)
	srv := httptest.NewServer(handler)
	defer srv.Close()

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close(websocket.StatusNormalClosure, "") }()

	subMsg, _ := json.Marshal(wsSubscribe{
		Action: "subscribe", API: "ladder", Instance: "cl", Func: "watch_state", RateMS: 10,
	})
	if err := conn.Write(ctx, websocket.MessageText, subMsg); err != nil {
		t.Fatalf("subscribe: %v", err)
	}

	// Wait until the loop demonstrably runs.
	waitFor(t, "the push loop to call the watch", func() bool { return atomic.LoadInt32(&calls) > 0 })

	n := reg.UnregisterByInstance("cl")
	returned.Store(true)
	running := atomic.LoadInt32(&inside)
	if n != 1 {
		t.Fatalf("unregistered %d APIs, want 1", n)
	}

	// From the moment UnregisterByInstance returned, the callback must be
	// dead: none still running, and none starting later -- the module behind
	// it is gone. Once the loop goroutine has ended no call can come any more,
	// so the count of late calls is final then.
	if running != 0 {
		t.Errorf("%d watch callbacks still running when UnregisterByInstance returned", running)
	}
	waitFor(t, "the push loop to end", func() bool { return pushLoops() == 0 })
	if l := atomic.LoadInt32(&late); l != 0 {
		t.Errorf("watch called %d times after UnregisterByInstance returned", l)
	}
}

// A subscribe that resolved its API just before an unload swept the registry
// must not slip a fresh loop in behind the sweep: trackSub re-checks under
// the registry lock and refuses.
func TestWatchTrackSubRefusesAfterUnregister(t *testing.T) {
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{APIName: "ladder", Instance: "cl"})

	reg.UnregisterByInstance("cl")
	cancelled := false
	_, _, ok := reg.trackSub("ladder", "cl", func() { cancelled = true })
	if ok {
		t.Error("trackSub accepted a subscription for an unregistered instance")
	}
	if !cancelled {
		t.Error("the refused subscription's context was not cancelled")
	}
}

// readAck reads the next frame and requires it to be the acknowledgement of
// sub: the point from which every change of that watch reaches the client.
func readAck(t *testing.T, ctx context.Context, conn *websocket.Conn, sub wsSubscribe) {
	t.Helper()
	_, data, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("read the acknowledgement of %s: %v", sub.Func, err)
	}
	var a wsSubscribed
	if err := json.Unmarshal(data, &a); err != nil {
		t.Fatalf("unmarshal the acknowledgement: %v", err)
	}
	if want := (wsSubscribed{Type: "subscribed", API: sub.API, Instance: sub.Instance, Func: sub.Func}); a != want {
		t.Fatalf("frame %s, want the acknowledgement %+v", data, want)
	}
}

// subscribeEcho subscribes to test/default/<fn>, reads the acknowledgement and
// returns the connection.
func subscribeEcho(t *testing.T, ctx context.Context, reg *WatchRegistry, fn string) *websocket.Conn {
	t.Helper()
	srv := httptest.NewServer(NewWatchHandler(reg))
	t.Cleanup(srv.Close)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(websocket.StatusNormalClosure, "") })
	sub := wsSubscribe{Action: "subscribe", API: "test", Instance: "default", Func: fn, RateMS: 20}
	data, _ := json.Marshal(sub)
	if err := conn.Write(ctx, websocket.MessageText, data); err != nil {
		t.Fatalf("write subscribe: %v", err)
	}
	readAck(t, ctx, conn, sub)
	return conn
}

// An Events watch (a drain: every result is a new batch) must deliver a batch
// that reads exactly like the one before it. The error channel lost the
// operator messages of every second identical program run this way: the
// second batch was suppressed as "unchanged".
func TestWatchEventsSendsIdenticalBatches(t *testing.T) {
	var polls atomic.Int32
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{{
			Name:        "get_events",
			DefaultRate: 20 * time.Millisecond,
			Events:      true,
			Watch: func() (json.RawMessage, error) {
				// Batches on polls 1, 3 and 5, all the same; nothing between.
				if n := polls.Add(1); n <= 5 && n%2 == 1 {
					return json.RawMessage(`["same"]`), nil
				}
				return nil, nil
			},
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()
	conn := subscribeEcho(t, ctx, reg, "get_events")
	for i := 0; i < 3; i++ {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("batch %d of 3 never arrived: %v", i+1, err)
		}
		var u wsUpdate
		if err := json.Unmarshal(data, &u); err != nil || string(u.Data) != `["same"]` {
			t.Fatalf("batch %d: got %s (err %v)", i+1, data, err)
		}
	}
}

// A state watch still sends a value only when it changes.
func TestWatchStateSuppressesUnchanged(t *testing.T) {
	var polls atomic.Int32
	reg := NewWatchRegistry()
	reg.Register(&WatchAPI{
		APIName:  "test",
		Instance: "default",
		Watches: []WatchFuncMeta{{
			Name:        "get_state",
			DefaultRate: 20 * time.Millisecond,
			Watch: func() (json.RawMessage, error) {
				if polls.Add(1) < 10 {
					return json.RawMessage(`{"v":1}`), nil
				}
				return json.RawMessage(`{"v":2}`), nil
			},
		}},
	})
	ctx, cancel := context.WithTimeout(context.Background(), testHang)
	defer cancel()
	conn := subscribeEcho(t, ctx, reg, "get_state")
	for i, want := range []string{`{"v":1}`, `{"v":2}`} {
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("update %d: %v", i, err)
		}
		var u wsUpdate
		if err := json.Unmarshal(data, &u); err != nil || string(u.Data) != want {
			t.Fatalf("update %d: got %s, want data %s", i, data, want)
		}
	}
}
