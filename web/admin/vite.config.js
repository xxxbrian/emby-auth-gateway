import { defineConfig } from 'vite';
import { svelte } from '@sveltejs/vite-plugin-svelte';
import tailwindcss from '@tailwindcss/vite';

// `npm run dev` proxies API calls to a local gateway (default 127.0.0.1:18090).
const gateway = process.env.ADMIN_DEV_GATEWAY || 'http://127.0.0.1:18090';

export default defineConfig({
  plugins: [tailwindcss(), svelte()],
  base: '/admin/',
  build: {
    outDir: '../../internal/adminui/dist',
    emptyOutDir: true,
    chunkSizeWarningLimit: 700,
  },
  server: {
    proxy: {
      '/admin/api': { target: gateway, changeOrigin: false },
      '/api': { target: gateway, changeOrigin: false },
    },
  },
});
