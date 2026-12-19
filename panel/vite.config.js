import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'

// The panel is served from the daemon root and from a single embedded
// filesystem, so every reference is relative (`base: './'`): the same dist works
// at `/` and under a reverse-proxy prefix without a rebuild (§12, §10.4).
export default defineConfig({
  base: './',
  plugins: [react()],
  build: {
    outDir: 'dist',
    // The embedded directory is the build output and nothing else: a stale
    // asset that is no longer referenced would otherwise be served forever.
    emptyOutDir: true,
    // No source maps: dist ships inside the binary (§3.1).
    sourcemap: false,
  },
})
