import { defineConfig } from 'vite';

export default defineConfig({
  build: { license: { fileName: 'assets/third-party-licenses.json' } },
  server: {
    host: '127.0.0.1',
    port: 5174,
    strictPort: true,
    proxy: { '/api': 'http://127.0.0.1:8074', '/readyz': 'http://127.0.0.1:8074' },
  },
});
