import { defineConfig, loadEnv } from 'vite'
import vue from '@vitejs/plugin-vue'
import Components from 'unplugin-vue-components/vite'
import {AntDesignVueResolver} from 'unplugin-vue-components/resolvers'

// https://vitejs.dev/config/
export default defineConfig(({ command, mode }) => {
  const backend = loadEnv(mode, '.', 'MYIPTV_').MYIPTV_BACKEND
  const target = backend || 'http://192.168.1.2:7709'

  if (command === 'serve' && !backend) {
    console.warn(`MYIPTV_BACKEND is not set; using ${target}, which may not be the correct backend address.`)
  }

  return {
    plugins: [
      vue(),
      Components({
        resolvers: [AntDesignVueResolver({
          importStyle: 'less',
        })],
      }),
    ],
    server: {
      proxy: {
        '/api': target,
        '^/iptv(?:/|\\?|$)': target,
      },
    },
  }
})
