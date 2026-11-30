import fs from 'node:fs';
import { defineConfig } from 'tsup';

const rawPkg = JSON.parse(fs.readFileSync(new URL('./package.json', import.meta.url), 'utf8')) as {
  name: string;
  version: string;
  bin: Record<string, string>;
  engines?: { node?: string };
};

export default defineConfig({
  entry: ['src/index.ts'],
  format: ['esm'],
  target: 'node24',
  outDir: 'dist',
  clean: true,
  shims: false,
  dts: false,
  sourcemap: false,
  banner: { js: '#!/usr/bin/env node' },
  noExternal: [/.*/],
  define: {
    __BUNDLED_PKG__: JSON.stringify({
      name: rawPkg.name,
      version: rawPkg.version,
      bin: rawPkg.bin,
      engines: rawPkg.engines,
    }),
  },
});
