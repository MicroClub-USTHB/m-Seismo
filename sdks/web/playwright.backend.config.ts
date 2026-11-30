import { defineConfig, devices } from '@playwright/test';

/**
 * The web SDK against the real m-Seismo backend, started with Docker:
 *
 *   make web-e2e-backend          (from the repository root)
 *
 * or, with a backend already running:
 *
 *   BACKEND_URL=http://localhost:8080 npm run test:e2e:backend
 *
 * The test page is served on its own port, so every request is a real
 * cross-origin call, as on a customer's site.
 */
const PORT = 5180;

export default defineConfig({
  testDir: './tests/backend',
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 1 : 0,
  reporter: [['list']],
  use: {
    baseURL: `http://localhost:${PORT}`,
    trace: 'retain-on-failure',
  },
  projects: [
    { name: 'chromium', use: { ...devices['Desktop Chrome'] } },
    { name: 'webkit', use: { ...devices['Desktop Safari'] } },
  ],
  webServer: {
    command: `npx vite --port ${PORT} --strictPort`,
    url: `http://localhost:${PORT}/backend.html`,
    reuseExistingServer: !process.env.CI,
    timeout: 120_000,
  },
});
