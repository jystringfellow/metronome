import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';

export default defineConfig({
  base: '/ui-v2/',
  plugins: [react()],
  build: {
    outDir: '../internal/api/ui-v2',
    emptyOutDir: true,
    assetsInlineLimit: 0,
    modulePreload: { polyfill: false },
    cssCodeSplit: false,
    rollupOptions: {
      output: {
        entryFileNames: 'assets/index.js',
        chunkFileNames: 'assets/[name].js',
        assetFileNames: asset => asset.names.includes('style.css') ? 'assets/index.css' : 'assets/[name][extname]',
      },
    },
  },
});
