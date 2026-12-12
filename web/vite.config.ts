import { defineConfig } from 'vite'
import { svelte } from '@sveltejs/vite-plugin-svelte'

// Development is loopback-only. Production serves these same-origin assets
// directly from vod-core; no CORS exception or remote origin is needed.
const core = 'http://127.0.0.1:18765'
export default defineConfig({
  plugins: [svelte()],
  // Lazy editor chunks and their CSS must remain in the existing flat hashed
  // Windows installer allowlist. Do not broaden the installer path contract.
  build: {
    rolldownOptions: {
      output: {
        entryFileNames: 'assets/index-[hash].js',
        chunkFileNames: 'assets/index-[hash].js',
        assetFileNames: 'assets/index-[hash][extname]'
      }
    }
  },
  worker: {
    format: 'es',
    rolldownOptions: {
      output: {
        // Core only grants root service-worker scope to this exact generated
        // entry family. Keep the filename and single-file contract explicit.
        entryFileNames: chunk => {
          if (chunk.name !== 'admin-media-worker') throw new Error('Unexpected Studio worker entry: ' + chunk.name)
          return 'assets/admin-media-worker-[hash:16].js'
        },
        hashCharacters: 'hex',
        codeSplitting: false
      }
    }
  },
  server: {
    host: '127.0.0.1',
    port: 5173,
    strictPort: true,
    proxy: {
      '/api': {
        target: core,
        changeOrigin: true,
        configure(proxy) {
          proxy.on('proxyReq', (proxyReq, req) => {
            // Rewrite only the trusted development origin, never arbitrary origins.
            if (req.headers.origin === 'http://127.0.0.1:5173' ||
                req.headers.origin === 'http://localhost:5173') {
              proxyReq.setHeader('Origin', core)
            }
          })
        }
      }
    }
  }
})
