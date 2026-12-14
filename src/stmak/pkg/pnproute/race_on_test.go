// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

//go:build race

package pnproute

// raceBuild: the race detector slows the code under test several times over,
// so a latency budget cannot be judged in this build.
const raceBuild = true
