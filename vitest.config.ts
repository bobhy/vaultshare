import { defineConfig } from 'vitest/config';
import path from 'node:path';

export default defineConfig({
	plugins: [
		{
			name: 'mock-wasm-binary',
			enforce: 'pre',
			resolveId(id) {
				if (id.endsWith('.wasm')) {
					return '\0virtual:mock-plugin-wasm';
				}
				return null;
			},
			load(id) {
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
	},
});
