// Copyright (C) 2026 Sascha Ittner <sascha.ittner@modusoft.de>
// SPDX-License-Identifier: GPL-2.0-or-later

import { defineConfig } from 'vitest/config';

export default defineConfig({
  resolve: {
    // `vue-tsc -b` (run by `npm run build`) emits gitignored .js artifacts
    // next to the .ts sources, and Vite's default extension order would
    // resolve extensionless imports to those stale .js files. Prefer .ts so
    // the tests always exercise the sources.
    extensions: ['.ts', '.mts', '.tsx', '.mjs', '.js', '.jsx', '.json'],
  },
  test: {
    // No verdict from elapsed time: a per-test or per-hook timeout fails a
    // correct test on a loaded host. A hang is bounded by the CI job.
    testTimeout: 0,
    hookTimeout: 0,
    environment: 'happy-dom',
    // Only .ts test sources — never the .js artifacts vue-tsc emits for them.
    include: ['src/**/*.test.ts'],
  },
});
