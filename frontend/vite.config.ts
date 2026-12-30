import { readFileSync } from 'fs'
import { resolve } from 'path'
import vue from '@vitejs/plugin-vue'
import { defineConfig } from 'vite'

// Build output lands in ../static so FastAPI (app/main.py) can serve the SPA
// directly — see docs/ARCHITECTURE.md "Platform service". `base: '/static/'`
// matches the mount path main.py uses for StaticFiles.
const API = process.env.VITE_API_TARGET ?? 'http://localhost:8000'

export default defineConfig(({ command }) => ({
  plugins: [vue()],
  define: { __VERSION__: JSON.stringify(process.env.PICOPAAS_VERSION || readFileSync(resolve(import.meta.dirname, '../VERSION'), 'utf8').trim()) },
  base: command === 'build' ? '/static/' : '/',
  build: {
    outDir: '../static',
    emptyOutDir: true,
    // Never inline fonts as data: URIs; the CSP is font-src 'self' (small unicode-range subsets would otherwise inline).
    assetsInlineLimit: (file) => (file.endsWith('.woff2') ? false : undefined),
  },
  resolve: {
    alias: {
      '@': resolve(import.meta.dirname, './src'),
    },
  },
  server: {
    // The API sits at the root and shares paths with SPA routes (/apps, /admin), so page loads stay here and everything
    // else that isn't Vite's own goes to the API.
    proxy: {
      '^/(?!@|src/|node_modules/|favicon|theme-init|site\\.webmanifest|.*\\.(png|svg|ico|woff2)$)': {
        target: API,
        bypass: (req) => (req.headers.accept?.includes('text/html') ? '/index.html' : undefined),
      },
    },
  },
}))
