// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later
package pathres

import "syscall"

// mkfifo creates a FIFO for the non-regular-file tests.
func mkfifo(path string) error { return syscall.Mkfifo(path, 0o600) }
