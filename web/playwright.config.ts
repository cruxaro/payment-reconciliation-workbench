import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: './e2e',
  workers: 1,
  fullyParallel: false,
  timeout: 120_000,
  expect: { timeout: 14_000 },
  use: {
    channel: 'chromium',
    actionTimeout: 8_000,
    baseURL: process.env.WORKBENCH_URL ?? 'http://127.0.0.1:8074',
    viewport: { width: 1440, height: 1000 },
    trace: 'retain-on-failure',
  },
});
