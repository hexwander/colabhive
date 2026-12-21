import fs from 'node:fs';
import path from 'node:path';
import { defineConfig } from 'vite';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';

const backendTarget = process.env.COLABHIVE_DEV_API || 'http://127.0.0.1:7860';
const wsTarget = backendTarget.replace(/^http/, 'ws');

export default defineConfig(({ mode }) => {
  const isPages = mode === 'pages' || process.env.VITE_DEMO_SITE === 'true';

  return {
    base: isPages ? process.env.VITE_BASE_PATH || './' : '/',
    define: isPages
      ? {
          'import.meta.env.VITE_DEMO_SITE': JSON.stringify('true'),
        }
      : undefined,
    plugins: [
      react(),
      tailwindcss(),
      {
        name: 'preserve-web-dist-gitkeep',
        closeBundle() {
          if (!isPages) {
            const distDir = path.resolve(__dirname, 'dist');
            fs.mkdirSync(distDir, { recursive: true });
            const keep = path.join(distDir, '.gitkeep');
            if (!fs.existsSync(keep)) fs.writeFileSync(keep, '');
          }
        },
      },
    ],
    resolve: {
      alias: {
        '@': '/src',
      },
    },
    server: {
      port: 5173,
      strictPort: false,
      proxy: {
        '/api': {
          target: backendTarget,
          changeOrigin: true,
          ws: true,
        },
        '/mcp': {
          target: backendTarget,
          changeOrigin: true,
        },
        '/ws': {
          target: wsTarget,
          ws: true,
          changeOrigin: true,
        },
      },
    },
    build: {
      outDir: isPages ? 'dist-pages' : 'dist',
      emptyOutDir: true,
      sourcemap: false,
      target: 'es2022',
    },
  };
});
