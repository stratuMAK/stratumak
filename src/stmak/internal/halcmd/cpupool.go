// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package halcmd

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// cpuPool manages a pool of isolated physical CPU cores for automatic
// thread-to-CPU assignment.  The pool is initialized once at startup via
// InitCPUPool(). Each call to CreateThreadCPU with cpu=-1 pops the next
// available core from the pool; once the pool is exhausted, further threads
// co-locate onto the last-assigned isolated core rather than floating onto the
// non-isolated housekeeping cores (see acquireCPU). Explicit cpu=N is the
// caller's deliberate choice and is honoured for any online CPU — isolated or
// not — with a warning when it isn't isolated.
type cpuPool struct {
	mu           sync.Mutex
	online       []int // all online CPUs, ascending; empty if topology is unknown
	isolated     []int // all isolated physical cores, sorted descending
	available    []int // remaining unassigned isolated cores, sorted descending
	lastAssigned int   // most recently assigned isolated core, -1 if none yet
	logger       *slog.Logger
	posixRT      bool // true if running with SCHED_FIFO (real RT)

	// reserved holds CPUs taken for newthread commands before they run
	// (ReserveThreadCPU), per thread name in command order; threadCPU the
	// CPU of every thread created, -1 for one without affinity.
	reserved  map[string][]reservation
	threadCPU map[string]int
}

// reservation is a CPU taken ahead for a newthread of a given cpu argument.
type reservation struct {
	requested int
	lease     cpuLease
}

var pool cpuPool

// InitCPUPool detects isolated physical CPU cores and prepares the
// auto-assignment pool. Must be called once after RtapiAppInit().
// The logger is used for pool-exhaustion warnings; pass nil to suppress.
func InitCPUPool(logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	topo, err := detectTopology()
	if err != nil {
		return err
	}

	// Build pool: isolated CPUs, preferring physical cores but including HT
	// siblings when both siblings of a core are isolated.  If only the
	// non-primary sibling is isolated (common: isolcpus=2,3 on a 4-logical-CPU
	// system where 0,2 and 1,3 are sibling pairs), we still use it — the
	// kernel has already removed it from the general scheduler.
	avail := append([]int(nil), topo.isolated...)
	sort.Sort(sort.Reverse(sort.IntSlice(avail)))

	posixRT := rtapiIsRealtime()

	pool.mu.Lock()
	pool.online = append([]int(nil), topo.online...)
	pool.isolated = append([]int(nil), avail...)
	pool.available = avail
	pool.lastAssigned = -1
	pool.logger = logger
	pool.posixRT = posixRT
	pool.reserved = nil
	pool.threadCPU = nil
	pool.mu.Unlock()

	if len(avail) > 0 {
		logger.Info("CPU pool initialized", "isolated_cores", avail, "posix_rt", posixRT)
	}
	return nil
}

// acquireCPU obtains a CPU for a newthread command.
//   - cpu=-1: auto-assign next free isolated core; once the pool is exhausted,
//     co-locate onto the last-assigned isolated core; -1 (no affinity) only if
//     there are no isolated cores at all (warn in RT mode).
//   - cpu>=0: an explicit pin request. Any online CPU is accepted — pinning is
//     the caller's deliberate choice and a machine without isolcpus must still
//     be able to place a thread. An isolated core is removed from the free list
//     (or co-located onto if already handed out); a non-isolated core is honoured
//     with a warning and does NOT become lastAssigned, so later auto-assigned
//     threads never inherit a non-isolated core. Only a CPU that is not online
//     is an error (hal_create_thread_cpu ignores the affinity return value, so an
//     out-of-range core would silently no-op).
//
// Co-location mirrors the classic base+servo-on-one-CPU model: threads are
// created fastest-first with descending priority, so a slower thread stacked
// onto a faster thread's core is simply preempted by it (rate monotonic) while
// still running on an isolated core, rather than floating onto the noisy
// non-isolated housekeeping cores.
// cpuLease records what one acquireCPU call changed, so a thread creation HAL
// then refuses can be undone precisely (releaseCPU). fromPool marks a core
// popped from the free list; prevLast is lastAssigned before the acquisition,
// restored only while this lease still owns it.
type cpuLease struct {
	cpu      int
	fromPool bool
	prevLast int
}

func acquireCPU(threadName string, cpu int) (cpuLease, error) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	lease := cpuLease{cpu: -1, prevLast: pool.lastAssigned}

	if cpu < 0 {
		// Auto-assign the next free isolated core.
		if len(pool.available) > 0 {
			assigned := pool.available[0]
			pool.available = pool.available[1:]
			pool.lastAssigned = assigned
			lease.cpu = assigned
			lease.fromPool = true
			return lease, nil
		}
		// Pool exhausted but at least one isolated core exists — co-locate
		// onto the last one handed out instead of dropping affinity.
		if pool.lastAssigned >= 0 {
			if pool.logger != nil {
				pool.logger.Info("isolated CPU pool exhausted, co-locating thread onto isolated core",
					"thread", threadName, "cpu", pool.lastAssigned)
			}
			lease.cpu = pool.lastAssigned
			return lease, nil
		}
		// No isolated cores at all — run without affinity.
		if pool.posixRT && pool.logger != nil {
			pool.logger.Warn("no isolated CPU available for thread, running without affinity",
				"thread", threadName)
		}
		return lease, nil
	}

	// Explicit cpu=N requested — remove it from the free list if still there.
	for i, c := range pool.available {
		if c == cpu {
			pool.available = append(pool.available[:i], pool.available[i+1:]...)
			pool.lastAssigned = cpu
			lease.cpu = cpu
			lease.fromPool = true
			return lease, nil
		}
	}
	// Already handed out but still an isolated core — co-locate onto it (an
	// explicit request is the caller's deliberate choice).
	for _, c := range pool.isolated {
		if c == cpu {
			pool.lastAssigned = cpu
			lease.cpu = cpu
			return lease, nil
		}
	}
	// Not isolated. Refuse only if we know the topology and the CPU isn't online.
	if len(pool.online) > 0 && !containsInt(pool.online, cpu) {
		return lease, fmt.Errorf("newthread %s: cpu=%d is not an online CPU (online: %v)",
			threadName, cpu, pool.online)
	}
	if pool.logger != nil {
		pool.logger.Warn("thread pinned to a non-isolated CPU, realtime performance will depend on other load on that core",
			"thread", threadName, "cpu", cpu, "isolated", pool.isolated)
	}
	// Deliberately not recorded as lastAssigned: auto-assigned threads must not
	// spill onto a non-isolated core just because someone pinned one here.
	lease.cpu = cpu
	return lease, nil
}

// releaseCPU undoes exactly what one acquireCPU changed, for a thread that HAL
// then refused to create. The core goes back to the FRONT of the free list (it
// was popped from there, and the next auto-assignment should prefer it again);
// lastAssigned is restored only if this lease still owns it — a concurrent
// acquisition that moved it on has recorded the truer value.
func releaseCPU(l cpuLease) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if l.fromPool && !containsInt(pool.available, l.cpu) {
		pool.available = append([]int{l.cpu}, pool.available...)
	}
	if pool.lastAssigned == l.cpu {
		pool.lastAssigned = l.prevLast
	}
}

// poolLogger returns the pool's logger (nil if none was installed). It is the
// halcmd package's only logger, installed by InitCPUPool at startup.
func poolLogger() *slog.Logger {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	return pool.logger
}

func containsInt(list []int, v int) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// --- CPU topology detection (moved from threadcfg/cpu_linux.go) ---

type cpuTopology struct {
	online        []int
	isolated      []int
	physicalCores map[int]bool
	siblingOf     map[int]int
}

func detectTopology() (*cpuTopology, error) {
	topo := &cpuTopology{
		physicalCores: make(map[int]bool),
		siblingOf:     make(map[int]int),
	}

	// The kernel's own online list is authoritative. runtime.NumCPU() is the
	// size of the process's startup affinity mask, not the highest CPU index —
	// under a restricted CPUAffinity/cpuset, or with a mid-range CPU offline, a
	// probe loop bounded by it never sees higher-numbered online CPUs, and
	// acquireCPU would then refuse a perfectly valid explicit pin as "not an
	// online CPU". The probe loop stays as the fallback.
	if data, err := os.ReadFile("/sys/devices/system/cpu/online"); err == nil {
		topo.online = parseCPUList(strings.TrimSpace(string(data)))
	}
	if len(topo.online) == 0 {
		for i := 0; i < runtime.NumCPU(); i++ {
			if cpuOnline(i) {
				topo.online = append(topo.online, i)
			}
		}
	}

	topo.isolated = parseIsolatedCPUs()

	seen := make(map[int]bool)
	for _, cpu := range topo.online {
		if seen[cpu] {
			continue
		}
		siblings := readSiblingsList(cpu)
		if len(siblings) == 0 {
			siblings = []int{cpu}
		}
		sort.Ints(siblings)
		primary := siblings[0]
		for _, s := range siblings {
			seen[s] = true
			topo.siblingOf[s] = primary
		}
		topo.physicalCores[primary] = true
	}

	return topo, nil
}

func cpuOnline(cpu int) bool {
	if cpu == 0 {
		return true
	}
	path := fmt.Sprintf("/sys/devices/system/cpu/cpu%d/online", cpu)
	data, err := os.ReadFile(path)
	if err != nil {
		dir := fmt.Sprintf("/sys/devices/system/cpu/cpu%d", cpu)
		if _, err := os.Stat(dir); err == nil {
			return true
		}
		return false
	}
	return strings.TrimSpace(string(data)) == "1"
}

func parseIsolatedCPUs() []int {
	data, err := os.ReadFile("/sys/devices/system/cpu/isolated")
	if err != nil {
		return nil
	}
	return parseCPUList(strings.TrimSpace(string(data)))
}

func readSiblingsList(cpu int) []int {
	path := filepath.Join(fmt.Sprintf("/sys/devices/system/cpu/cpu%d/topology/thread_siblings_list", cpu))
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return parseCPUList(strings.TrimSpace(string(data)))
}

func parseCPUList(s string) []int {
	if s == "" {
		return nil
	}
	var result []int
	for _, token := range strings.Split(s, ",") {
		token = strings.TrimSpace(token)
		if token == "" {
			continue
		}
		if idx := strings.IndexByte(token, '-'); idx >= 0 {
			a, err1 := strconv.Atoi(token[:idx])
			b, err2 := strconv.Atoi(token[idx+1:])
			if err1 != nil || err2 != nil {
				continue
			}
			for i := a; i <= b; i++ {
				result = append(result, i)
			}
		} else {
			n, err := strconv.Atoi(token)
			if err != nil {
				continue
			}
			result = append(result, n)
		}
	}
	sort.Ints(result)
	return result
}

// ReserveThreadCPU takes, now, the CPU a later "newthread name ... cpu=cpu"
// will get, and returns it (-1: no affinity).  The launcher reserves for every
// newthread of the HAL files right after parsing them, before any module is
// loaded: a module's New() runs before the wiring commands create the threads,
// yet may need to know where its realtime function will run (the EtherCAT
// master pins its NIC interrupts there before its bus scan).  The newthread
// command then uses the reservation instead of taking another CPU, so the
// answer given earlier is the CPU the thread gets.  Reservations are taken in
// command order, which is the order the threads would have taken them in.
func ReserveThreadCPU(name string, cpu int) (int, error) {
	lease, err := acquireCPU(name, cpu)
	if err != nil {
		return -1, err
	}
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.reserved == nil {
		pool.reserved = make(map[string][]reservation)
	}
	pool.reserved[name] = append(pool.reserved[name], reservation{requested: cpu, lease: lease})
	return lease.cpu, nil
}

// takeReservation hands the oldest reservation for a newthread of name and
// cpu to its creation; ok is false when there is none (a thread the HAL files
// did not declare, e.g. one created from the REST API).
func takeReservation(name string, cpu int) (cpuLease, bool) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	list := pool.reserved[name]
	for i, r := range list {
		if r.requested == cpu {
			pool.reserved[name] = append(list[:i:i], list[i+1:]...)
			if len(pool.reserved[name]) == 0 {
				delete(pool.reserved, name)
			}
			return r.lease, true
		}
	}
	return cpuLease{}, false
}

// recordThreadCPU notes the CPU of a created thread (forgetThreadCPU when it
// is deleted).
func recordThreadCPU(name string, cpu int) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if pool.threadCPU == nil {
		pool.threadCPU = make(map[string]int)
	}
	pool.threadCPU[name] = cpu
}

func forgetThreadCPU(name string) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	delete(pool.threadCPU, name)
}

// ThreadCPU reports the CPU thread name runs on, or will run on once the
// reserved newthread has run: -1 for no affinity.  ok is false for a thread
// that neither exists nor is reserved.
func ThreadCPU(name string) (cpu int, ok bool) {
	pool.mu.Lock()
	defer pool.mu.Unlock()
	if c, found := pool.threadCPU[name]; found {
		return c, true
	}
	if list := pool.reserved[name]; len(list) > 0 {
		return list[0].lease.cpu, true
	}
	return -1, false
}
