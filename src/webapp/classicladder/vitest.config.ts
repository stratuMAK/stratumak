// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

import { defineConfig } from 'vitest/config';

export default defineConfig({
  test: {
    // No verdict from elapsed time: a per-test or per-hook timeout fails a
    // correct test on a loaded host. A hang is bounded by the CI job.
    testTimeout: 0,
    hookTimeout: 0,
    // .ts only: vue-tsc -b emits gitignored .js next to the sources, which
    // must not be collected as (possibly stale) duplicate suites
    include: ['src/**/*.test.ts'],
    // The store reads window.location.origin at module load to point its
    // client at the server it was served from.
    environment: 'happy-dom',
    environmentOptions: {
      happyDOM: { url: 'http://localhost/' },
    },
  },
});
