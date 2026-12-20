import { defineConfig } from 'vitest/config';
import path from 'node:path';
import { gzipSync } from 'node:zlib';

export default defineConfig({
	plugins: [
		{
			name: 'mock-wasm-binary',
			enforce: 'pre',
			resolveId(id) {
				if (id.endsWith('.wasm.gz')) {
					return '\0virtual:mock-plugin-wasm-gz';
				}
				if (id.endsWith('.wasm')) {
					return '\0virtual:mock-plugin-wasm';
				}
				return null;
			},
			load(id) {
				if (id === '\0virtual:mock-plugin-wasm-gz') {
					const gz = gzipSync(new Uint8Array([0, 97, 115, 109, 1, 0, 0, 0]));
					return `export default new Uint8Array([${Array.from(gz).join(',')}]);`;
				}
				if (id === '\0virtual:mock-plugin-wasm') {
					return 'export default new Uint8Array([0, 97, 115, 109]);';
				}
				return null;
			},
		},
	],
	resolve: {
		alias: {
			obsidian: path.resolve(import.meta.dirname, 'src/__mocks__/obsidian.ts'),
		},
	},
	test: {
		environment: 'happy-dom',
		setupFiles: ['src/test-setup.ts'],
		include: ['src/**/*.test.ts'],
		coverage: {
			provider: 'v8',
			reportsDirectory: 'build/coverage-ts',
			reporter: ['text', 'html'],
			include: ['src/**/*.ts'],
			exclude: [
				'src/**/*.test.ts',
				'src/__mocks__/**',
				'src/test-helpers.ts',
				'src/test-setup.ts',
				'src/*.generated.ts',
			],
		},
	},
});
