//go:build cgo

// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-only
package halcmd_test

// Blank-import hallibtest so this package's test binary links the HAL C symbols.
// See internal/hallib/hallibtest for why (one file per test binary is required).
import _ "github.com/stratuMAK/stratumak/src/stmak/internal/hallib/hallibtest"
