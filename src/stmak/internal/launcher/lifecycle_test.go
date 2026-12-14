// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package launcher

import (
	"errors"
	"log/slog"
	"net"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stratuMAK/stratumak/src/stmak/internal/apiserver"
	"github.com/stratuMAK/stratumak/src/stmak/pkg/stmak"
)

// countingModule records its lifecycle calls and reproduces the failure mode a
// second Stop() has in a real module: it closes a channel, so stopping twice
// panics with "close of closed channel" (mqttbridge's bridge.stop and
// milltask's mcode worker shutdown are exactly this shape).
type countingModule struct {
	mu       sync.Mutex
	starts   int
	stops    int
	destroys int
	startErr error // when set, Start reports this failure
	stopCh   chan struct{}
}

var _ stmak.Module = (*countingModule)(nil)

func newCountingModule() *countingModule {
	return &countingModule{stopCh: make(chan struct{})}
}

func (m *countingModule) Start() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.starts++
	return m.startErr
}

func (m *countingModule) Stop() {
	m.mu.Lock()
	m.stops++
	m.mu.Unlock()
	close(m.stopCh)
}

func (m *countingModule) Destroy() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.destroys++
}

func (m *countingModule) counts() (starts, stops, destroys int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.starts, m.stops, m.destroys
}

// testHang bounds a wait for something another goroutine is supposed to do.
// A hang guard, not part of any verdict: a passing case spends none of it.
const testHang = 60 * time.Second

// waitParked waits until a goroutine whose innermost frame outside the
// runtime is fn is blocked in a select: a point it cannot leave on its own.
func waitParked(t *testing.T, fn, what string) {
	t.Helper()
	deadline := time.Now().Add(testHang)
	for !parkedInSelect(fn) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func parkedInSelect(fn string) bool {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	for _, g := range strings.Split(string(buf), "\n\n") {
		lines := strings.Split(g, "\n")
		if !strings.Contains(lines[0], "[select") {
			continue
		}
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

func testLauncher() *Launcher {
	return &Launcher{
		logger:     slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		shutdownCh: make(chan struct{}),
	}
}

// TestStopGoModules_WithoutStart is the L-4 contract test: the launcher stops
// every loaded Go module even when none of them was started (startGoModules
// returning an error mid-loop leaves the rest loaded-but-not-started, and
// goModule deliberately carries no `started` flag). stmak.Module.Stop is
// therefore specified to be safe without a preceding Start — this pins the
// launcher half of that contract.
func TestStopGoModules_WithoutStart(t *testing.T) {
	l := testLauncher()
	mods := []*countingModule{newCountingModule(), newCountingModule()}
	for i, m := range mods {
		l.goModules = append(l.goModules, &goModule{mod: m, name: string(rune('a' + i))})
	}

	l.stopGoModules()
	l.destroyGoModules()

	for i, m := range mods {
		starts, stops, destroys := m.counts()
		if starts != 0 {
			t.Errorf("module %d: started %d times, want 0", i, starts)
		}
		if stops != 1 {
			t.Errorf("module %d: stopped %d times, want exactly 1", i, stops)
		}
		if destroys != 1 {
			t.Errorf("module %d: destroyed %d times, want exactly 1", i, destroys)
		}
	}
}

// TestDoCleanup_HALUninitialized_StopsModulesOnce covers the shutdown path taken
// when startup failed before hal.NewComponent (halComp == nil). That branch used
// to re-run stopCModules/stopGoModules after the unconditional stops higher up
// in doCleanup, i.e. a second Stop() on every loaded module — which the
// lifecycle contract forbids and which panics for any module that closes its own
// stop channel. Mutation check: restoring the duplicate stopGoModules() call in
// cleanup.go makes this test panic.
func TestDoCleanup_HALUninitialized_StopsModulesOnce(t *testing.T) {
	l := testLauncher()
	m := newCountingModule()
	l.goModules = append(l.goModules, &goModule{mod: m, name: "gomod"})

	l.doCleanup() // halComp == nil, ini == nil, apiServer == nil, retain == nil

	starts, stops, destroys := m.counts()
	if starts != 0 || stops != 1 || destroys != 1 {
		t.Errorf("lifecycle calls = (start %d, stop %d, destroy %d), want (0, 1, 1)",
			starts, stops, destroys)
	}
}

// TestWatchSignals_ExitsOnShutdown is the L-6 regression: the signal watcher
// used to block forever on <-sigCh, so it outlived the shutdown it was watching
// for and left signal.Notify delivering into a channel nobody reads — a leaked
// goroutine plus a leaked runtime signal registration per Launcher (visible as
// soon as two are built in one process, e.g. in tests). It now also selects on
// shutdownCh and calls signal.Stop on the way out.
func TestWatchSignals_ExitsOnShutdown(t *testing.T) {
	l := testLauncher()
	done := l.watchSignals()

	// The watcher waits in its select for a signal or the shutdown, and
	// nothing else can wake it: parked there, it has not exited early.
	waitParked(t, "watchSignals.func1", "the signal watcher to wait")
	select {
	case <-done:
		t.Fatal("watcher exited before shutdown was signalled")
	default:
	}

	l.shutdown()

	select {
	case <-done:
	case <-time.After(testHang):
		t.Fatal("watcher still running after shutdown — signal registration leaked")
	}
}

// TestDoCleanup_ReleasesSignalWatcher checks the other half of L-6: cleanup
// reached without the shutdown channel ever being closed (a startup error
// return, or halrun finishing its one-shot file) must still release the watcher.
func TestDoCleanup_ReleasesSignalWatcher(t *testing.T) {
	l := testLauncher()
	done := l.watchSignals()

	l.doCleanup()

	select {
	case <-done:
	case <-time.After(testHang):
		t.Fatal("watcher still running after doCleanup")
	}
}

// TestStopAPIServer_IdempotentAndConcurrent is the L-5 regression: l.apiServer
// was written and nil'd with no synchronisation, safe only because of the
// current start-before-stop call order. stopAPIServer now takes the server out
// of the field under apiMu, so a second (or concurrent) caller shuts nothing
// down twice and no reader can observe a torn field.
func TestStopAPIServer_IdempotentAndConcurrent(t *testing.T) {
	apiserver.SetDefaultRegistry(apiserver.NewRegistry())
	// An ephemeral port: createAPIServer binds for real, and a unit test must
	// not fail because this machine happens to be running LinuxCNC on the
	// configured one (nor collide with a second test run).
	t.Setenv("STMAK_REST_ADDR", "127.0.0.1:0")
	l := testLauncher()
	if err := l.createAPIServer(); err != nil {
		t.Fatalf("createAPIServer: %v", err)
	}

	if l.apiServerRef() == nil {
		t.Fatal("createAPIServer did not install a server")
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = l.apiServerRef()
			l.stopAPIServer()
		}()
	}
	wg.Wait()

	if got := l.apiServerRef(); got != nil {
		t.Errorf("apiServer = %v after stop, want nil", got)
	}
	l.stopAPIServer() // still a no-op
}

// TestStartGoModules_PartialFailure is the fault path the whole Stop-without-
// Start contract exists for: a module's Start() fails, so startGoModules bails
// mid-loop and the modules after it are loaded-but-never-started. The launcher
// must still tear all of them down — exactly once each — rather than leaking the
// ones it did start or double-stopping the ones it did not.
func TestStartGoModules_PartialFailure(t *testing.T) {
	l := testLauncher()
	first, boom, never := newCountingModule(), newCountingModule(), newCountingModule()
	boom.startErr = errors.New("no device")
	for i, m := range []*countingModule{first, boom, never} {
		l.goModules = append(l.goModules, &goModule{mod: m, name: string(rune('a' + i))})
	}

	err := l.startGoModules()
	if err == nil {
		t.Fatal("startGoModules returned nil despite a failing module")
	}
	if !strings.Contains(err.Error(), "no device") || !strings.Contains(err.Error(), `"b"`) {
		t.Errorf("error = %q, want it to name the failing module and its cause", err)
	}
	if starts, _, _ := never.counts(); starts != 0 {
		t.Errorf("module after the failure was started %d times, want 0", starts)
	}

	l.doCleanup()

	for name, m := range map[string]*countingModule{"started": first, "failed": boom, "never-started": never} {
		if _, stops, destroys := m.counts(); stops != 1 || destroys != 1 {
			t.Errorf("%s module: (stop %d, destroy %d), want (1, 1)", name, stops, destroys)
		}
	}
}

// TestFail_FirstErrorWinsAndTriggersShutdown covers the fatal-runtime-error path
// (the REST server dying): the error must reach Run's return value so the
// process exits non-zero instead of lingering as a headless zombie, the FIRST
// error must win, and the ordered shutdown must be triggered exactly once.
func TestFail_FirstErrorWinsAndTriggersShutdown(t *testing.T) {
	l := testLauncher()
	firstErr := errors.New("REST API server: bind: address already in use")

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i == 0 {
				l.fail(firstErr)
				return
			}
			<-l.shutdownCh // let the first one land before piling on
			l.fail(errors.New("later error"))
		}(i)
	}
	wg.Wait()

	select {
	case <-l.shutdownCh:
	default:
		t.Fatal("fail() did not trigger shutdown")
	}
	l.fatalMu.Lock()
	got := l.fatalErr
	l.fatalMu.Unlock()
	if !errors.Is(got, firstErr) {
		t.Errorf("fatalErr = %v, want the first error %v", got, firstErr)
	}
}

// TestCreateAPIServer_BindFailureIsReported pins where a taken REST address is
// discovered. The bind used to happen inside the serve goroutine at the very
// end of startup, so a port conflict surfaced only after realtime was running,
// motmod was loaded, HAL threads were started and the interpreter was up — a
// fully started machine, torn straight back down. createAPIServer binds, so
// Run() can refuse before touching realtime.
func TestCreateAPIServer_BindFailureIsReported(t *testing.T) {
	apiserver.SetDefaultRegistry(apiserver.NewRegistry())

	// Hold an address, then point a launcher at it.
	blocker, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer func() { _ = blocker.Close() }()
	t.Setenv("STMAK_REST_ADDR", blocker.Addr().String())

	l := testLauncher()
	err = l.createAPIServer()
	if err == nil {
		l.stopAPIServer()
		t.Fatal("createAPIServer on a taken address succeeded, want a bind error")
	}
	if !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("error = %v, want it to name the bind failure", err)
	}
	if l.apiListenerRef() != nil {
		t.Error("a failed bind left a listener installed")
	}
}

// TestCreateAPIServer_ListenerClosedOnStop pins that a bind which never got as
// far as being served is still released. http.Server.Shutdown only knows about
// listeners it is serving, so without an explicit close the socket would
// outlive a launcher that failed a later startup step — and the next start
// would hit "address already in use" caused by its own predecessor.
func TestCreateAPIServer_ListenerClosedOnStop(t *testing.T) {
	apiserver.SetDefaultRegistry(apiserver.NewRegistry())
	t.Setenv("STMAK_REST_ADDR", "127.0.0.1:0")

	l := testLauncher()
	if err := l.createAPIServer(); err != nil {
		t.Fatalf("createAPIServer: %v", err)
	}
	ln := l.apiListenerRef()
	if ln == nil {
		t.Fatal("createAPIServer installed no listener")
	}
	addr := ln.Addr().String()

	l.stopAPIServer() // never served

	if l.apiListenerRef() != nil {
		t.Error("stopAPIServer left the listener installed")
	}
	// The address must be free again — the real proof, rather than trusting
	// that Close was called.
	again, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("address still held after stop: %v", err)
	}
	_ = again.Close()
}

// serveTestAPIServer binds an ephemeral REST server, starts serving it, and
// returns the launcher once the port has answered a request — so a stop that
// follows cannot race the serve goroutine into existence and pass vacuously.
func serveTestAPIServer(t *testing.T) *Launcher {
	t.Helper()
	apiserver.SetDefaultRegistry(apiserver.NewRegistry())
	apiserver.SetDefaultWatchRegistry(apiserver.NewWatchRegistry())
	t.Setenv("STMAK_REST_ADDR", "127.0.0.1:0")

	l := testLauncher()
	if err := l.createAPIServer(); err != nil {
		t.Fatalf("createAPIServer: %v", err)
	}
	addr := l.apiListenerRef().Addr().String()
	l.startAPIServer()

	deadline := time.Now().Add(testHang)
	for {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err == nil {
			_ = conn.Close()
			return l
		}
		if time.Now().After(deadline) {
			t.Fatalf("REST server never accepted a connection on %s: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// fatal returns the launcher's recorded fatal error, read under its mutex.
func (l *Launcher) fatal() error {
	l.fatalMu.Lock()
	defer l.fatalMu.Unlock()
	return l.fatalErr
}

// TestStopAPIServer_CleanStopIsNotFatal pins that an orderly teardown is not
// reported as a crash. doCleanup closes the pre-bound listener itself (see
// TestCreateAPIServer_ListenerClosedOnStop), and net/http only translates the
// resulting accept failure into ErrServerClosed when its own Shutdown is what
// closed the listener — so every clean stop reached the serve goroutine as a
// raw "use of closed network connection". That was logged at ERROR and stored
// in fatalErr, which is Run's return value: an ordinary SIGTERM looked like a
// failed one, and the smoke test's log carried an ERROR line on the happy path.
func TestStopAPIServer_CleanStopIsNotFatal(t *testing.T) {
	l := serveTestAPIServer(t)

	l.shutdown() // doCleanup's first act, before it touches the server
	l.stopAPIServer()

	// stopAPIServer joins the serve goroutine, so its verdict on the stop is
	// in: nothing can record a fatal error after this.
	if err := l.fatal(); err != nil {
		t.Fatalf("clean stop recorded a fatal error: %v", err)
	}
}

// TestServeAPIServer_UnexpectedStopIsFatal is the other half: silencing the
// clean stop must not silence a server that dies while the machine is meant to
// keep running. Losing the REST/WS endpoint locks every client out of a machine
// whose HAL threads keep running — a headless zombie — so it has to take the
// ordered-shutdown path. Here nothing requested a shutdown, so closing the
// listener under the serve goroutine is exactly that failure.
func TestServeAPIServer_UnexpectedStopIsFatal(t *testing.T) {
	l := serveTestAPIServer(t)

	// Close the listener without going through shutdown(): the server dies with
	// the launcher still expecting to serve.
	if err := l.apiListenerRef().Close(); err != nil {
		t.Fatalf("closing the listener: %v", err)
	}

	select {
	case <-l.shutdownCh:
	case <-time.After(testHang):
		t.Fatal("a dead REST server did not trigger the ordered shutdown")
	}
	if err := l.fatal(); err == nil {
		t.Error("a dead REST server recorded no fatal error, so Run would exit 0")
	} else if !strings.Contains(err.Error(), "REST API server") {
		t.Errorf("fatalErr = %v, want it to name the REST API server", err)
	}
	l.stopAPIServer()
}

// phaseRecorder appends to a shared, ordered log so a test can assert what ran
// before what across modules, which per-module counters cannot express.
type phaseRecorder struct {
	log  *[]string
	mu   *sync.Mutex
	name string
}

func (m *phaseRecorder) record(phase string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	*m.log = append(*m.log, m.name+":"+phase)
}

func (m *phaseRecorder) Start() error { m.record("start"); return nil }
func (m *phaseRecorder) Stop()        { m.record("stop") }
func (m *phaseRecorder) Destroy()     { m.record("destroy") }

// lateRecorder is a phaseRecorder that also implements stmak.LateStopper.
type lateRecorder struct{ phaseRecorder }

func (m *lateRecorder) LateStop() { m.record("latestop") }

var _ stmak.Module = (*phaseRecorder)(nil)
var _ stmak.LateStopper = (*lateRecorder)(nil)

// TestLateStopGoModules_RunsAfterEveryStop pins the ordering guarantee the
// second stop phase exists for: every module's Stop must have run before any
// LateStop does. Stop order alone is just the reverse of load order, so a
// module that owns the transport its peers write through — the EtherCAT bus —
// cannot express "tear down last" with Stop, and taking the bus down early
// silently swallows motion's disable on the way to the drives.
func TestLateStopGoModules_RunsAfterEveryStop(t *testing.T) {
	var log []string
	var mu sync.Mutex

	// The transport-owning module is loaded LAST, which is the case that
	// breaks with Stop alone: reverse-order stopping would take it down first.
	plain := &phaseRecorder{log: &log, mu: &mu, name: "motion"}
	transport := &lateRecorder{phaseRecorder{log: &log, mu: &mu, name: "bus"}}

	l := testLauncher()
	l.goModules = append(l.goModules,
		&goModule{mod: plain, name: "motion"},
		&goModule{mod: transport, name: "bus"},
	)

	l.stopGoModules()
	l.lateStopGoModules()

	mu.Lock()
	got := strings.Join(log, ",")
	mu.Unlock()

	// Stops run in reverse load order, so the bus stops first — but its
	// LateStop must still come after motion's Stop.
	want := "bus:stop,motion:stop,bus:latestop"
	if got != want {
		t.Errorf("phase order = %q, want %q", got, want)
	}
}

// TestUnloadGoModule_RunsLateStop pins the runtime-unload half of the second
// stop phase. The shutdown path in doCleanup got the LateStop wiring when the
// phase was introduced, but a REST unload takes unloadGoModule/unloadCModule
// instead — and skipping the phase there deactivates the EtherCAT master with
// every slave still in OP, the exact failure LateStop exists to prevent.
func TestUnloadGoModule_RunsLateStop(t *testing.T) {
	var log []string
	var mu sync.Mutex

	transport := &lateRecorder{phaseRecorder{log: &log, mu: &mu, name: "bus"}}

	l := testLauncher()
	l.goModules = append(l.goModules, &goModule{mod: transport, name: "bus"})

	if err := l.unloadGoModule("bus"); err != nil {
		t.Fatalf("unloadGoModule: %v", err)
	}

	mu.Lock()
	got := strings.Join(log, ",")
	mu.Unlock()

	want := "bus:stop,bus:latestop,bus:destroy"
	if got != want {
		t.Errorf("phase order = %q, want %q", got, want)
	}
}

// TestLateStopGoModules_SkipsNonImplementors keeps LateStop optional: a module
// that does not implement stmak.LateStopper must simply be passed over, so
// adding the phase cannot disturb existing modules.
func TestLateStopGoModules_SkipsNonImplementors(t *testing.T) {
	var log []string
	var mu sync.Mutex

	plain := &phaseRecorder{log: &log, mu: &mu, name: "plain"}

	l := testLauncher()
	l.goModules = append(l.goModules, &goModule{mod: plain, name: "plain"})

	l.lateStopGoModules() // must not panic and must not record anything

	mu.Lock()
	n := len(log)
	mu.Unlock()
	if n != 0 {
		t.Errorf("late stop recorded %d calls on a non-implementor, want 0", n)
	}
}
