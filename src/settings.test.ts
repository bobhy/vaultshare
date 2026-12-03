/**
 * Unit tests for settings-tab validation.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import { fullScanSpacingError } from './settings';

describe('fullScanSpacingError', () => {
	it.each([
		{ name: 'below the interval', spacing: 10, interval: 60, rejected: false },
		{ name: 'equal to the interval', spacing: 60, interval: 60, rejected: false },
		{ name: 'above the interval', spacing: 120, interval: 60, rejected: true },
	])('$name', ({ spacing, interval, rejected }) => {
		const error = fullScanSpacingError(spacing, interval);
		if (rejected) {
			expect(error).toMatch(/60 minutes/);
		} else {
			expect(error).toBeUndefined();
		}
	});
});
