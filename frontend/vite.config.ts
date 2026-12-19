import { defineConfig } from 'vite'
import react from '@vitejs/plugin-react'
import { resolveICPNumber } from './src/lib/icpConfig.ts'

export default defineConfig({
  plugins: [react()],
  define: {
    __MASS_ICP_NUMBER__: JSON.stringify(resolveICPNumber()),
  },
  build: { sourcemap: false },
  server: { fs: { allow: ['..'] } },
})
