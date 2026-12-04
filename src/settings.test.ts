/**
 * Unit tests for settings-tab validation and conflict resolution rule normalization.
 *
 * @packageDocumentation
 */

import { describe, expect, it } from 'vitest';
import { fullScanSpacingError, normalizeSyncResolutionRules } from './settings';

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

describe('normalizeSyncResolutionRules', () => {
	it.each([
		{
			name: 'empty list falls back to default chain',
			input: [],
			want: ['merge', 'keepNewest', 'manual'],
		},
		{
			name: 'deduplicates, pins merge first and manual last, caps middle rules',
			input: ['manual', 'keepLocal', 'merge', 'keepLocal', 'keepDrive', 'keepOldest', 'keepNewest'],
			want: ['merge', 'keepLocal', 'keepDrive', 'keepOldest', 'manual'],
		},
		{
			name: 'appends manual terminator when absent',
			input: ['keepDrive'],
			want: ['keepDrive', 'manual'],
		},
	])('$name', ({ input, want }) => {
		expect(normalizeSyncResolutionRules(input)).toEqual(want);
	});
});
