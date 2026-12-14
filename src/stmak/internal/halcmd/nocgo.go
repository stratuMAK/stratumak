//go:build !cgo

// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only

package halcmd

import (
	"errors"
	"path"
	"unsafe"

	hal "github.com/stratuMAK/stratumak/src/stmak/pkg/hal"
)

// ErrNoCGO is returned by all stub functions when CGO is not available.
var ErrNoCGO = errors.New("halcmd: CGO is required but not available")

// --- CGO function stubs ---
// These provide stub implementations of all unexported halcmd functions defined
// in cgo.go (which is excluded from non-CGO builds). They allow the halcmd
// package to compile with CGO_ENABLED=0.

func halStartThreads() error                                   { return ErrNoCGO }
func halStopThreads() error                                    { return ErrNoCGO }
func halCreateThreadCPU(_ string, _ int64, _ int, _ int) error { return ErrNoCGO }
func halThreadDelete(_ string) error                           { return ErrNoCGO }
func halListComponents() ([]string, error)                     { return nil, ErrNoCGO }

// halFnmatch: without cgo there is no libc fnmatch. comp listing is unreachable
// here (halListComponents errors first), so a path.Match fallback suffices to
// keep the package compiling.
func halFnmatch(pattern, name string) bool { m, _ := path.Match(pattern, name); return m }
func halUnloadAll(_ int) error             { return ErrNoCGO }
func halLockDLHandle(_ unsafe.Pointer)     {}
func halUnlockDLHandle(_ unsafe.Pointer)   {}

func halNewSig(_ string, _ hal.PinType) error { return ErrNoCGO }
func halDelSig(_ string) error                { return ErrNoCGO }
func halRetain(_ string) error                { return ErrNoCGO }
func halUnretain(_ string) error              { return ErrNoCGO }
func halSetS(_, _ string) error               { return ErrNoCGO }
func halGetS(_ string) (string, error)        { return "", ErrNoCGO }
func halSType(_ string) (hal.PinType, error)  { return 0, ErrNoCGO }

func halSetP(_, _ string) error              { return ErrNoCGO }
func halGetP(_ string) (string, error)       { return "", ErrNoCGO }
func halPType(_ string) (hal.PinType, error) { return 0, ErrNoCGO }

func halNet(_ string, _ []string) error { return ErrNoCGO }
func halLinkPS(_, _, _ string) error    { return ErrNoCGO }
func halUnlinkP(_ string) error         { return ErrNoCGO }

func halAddF(_, _ string, _ int) error { return ErrNoCGO }
func halDelF(_, _ string) error        { return ErrNoCGO }

func halSetLock(_ int, _ string) error { return ErrNoCGO }
func halGetLock() int                  { return 0 }

func halAlias(_, _, _ string) error { return ErrNoCGO }
func halUnAlias(_, _ string) error  { return ErrNoCGO }

func halNewInst(_, _, _ string) error { return ErrNoCGO }
func halRtapiAppInit() error          { return ErrNoCGO }
func halRtapiAppCleanup()             {}
func halRtapiInitializeApp()          {}

func halListPins(_ string) ([]string, error)       { return nil, ErrNoCGO }
func halListSigs(_ string) ([]string, error)       { return nil, ErrNoCGO }
func halListRetainSigs(_ string) ([]string, error) { return nil, ErrNoCGO }
func halListParams(_ string) ([]string, error)     { return nil, ErrNoCGO }
func halListFuncts(_ string) ([]string, error)     { return nil, ErrNoCGO }
func halListThreads(_ string) ([]string, error)    { return nil, ErrNoCGO }

func halShowComps(_ string) ([]CompInfo, error)     { return nil, ErrNoCGO }
func halShowPins(_ string) ([]PinInfo, error)       { return nil, ErrNoCGO }
func halShowParams(_ string) ([]ParamInfo, error)   { return nil, ErrNoCGO }
func halShowSigs(_ string) ([]SigInfo, error)       { return nil, ErrNoCGO }
func halShowFuncts(_ string) ([]FunctInfo, error)   { return nil, ErrNoCGO }
func halShowThreads(_ string) ([]ThreadInfo, error) { return nil, ErrNoCGO }

func halStatus() (*StatusInfo, error)       { return nil, ErrNoCGO }
func halSave(_ string) ([]string, error)    { return nil, ErrNoCGO }
func halSetLogRing(_ unsafe.Pointer)        {}
func halLogRingSize() uintptr               { return 0 }
func halClearMsgHandler()                   {}
func halDelFunctsByComp(_ int) (int, error) { return 0, ErrNoCGO }
func halWaitCycleAdvance() error            { return ErrNoCGO }
func halFindCompID(_ string) int            { return 0 }
func rtapiIsRealtime() bool                 { return false }
