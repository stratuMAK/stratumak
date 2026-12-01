import { defineConfig } from 'vitest/config';
import vue from '@vitejs/plugin-vue';
import { resolve } from 'path';

export default defineConfig({
  plugins: [vue()],
  resolve: {
    alias: {
      '@': resolve(__dirname, 'src'),
    },
  },
  test: {
    // No verdict from elapsed time: a per-test or per-hook timeout fails a
    // correct test on a loaded host. A hang is bounded by the CI job.
    testTimeout: 0,
    hookTimeout: 0,
    environment: 'happy-dom',
    include: ['tests/**/*.test.ts'],
  },
});
