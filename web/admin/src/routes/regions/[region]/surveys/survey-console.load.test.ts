import { beforeEach, expect, it, vi } from 'vitest';

const { get } = vi.hoisted(() => ({ get: vi.fn() }));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return { ...actual, api: { ...actual.api, get } };
});

import { load } from './+page';

const regionArgs = {
	params: { region: '0' },
	parent: async () => ({}),
} as Parameters<typeof load>[0];

beforeEach(() => get.mockReset());

it('loads studies and survey response counts when the region supports surveys', async () => {
	const region = { id: 0, name: 'Tampa Bay', features: ['surveys'] };
	const studies = [{ id: 7, name: 'Rider research' }];
	const surveys = [
		{ id: 30, study_id: 7, name: 'Spring riders', response_count: 13 },
	];
	get
		.mockResolvedValueOnce(region)
		.mockResolvedValueOnce(studies)
		.mockResolvedValueOnce(surveys);
	await expect(load(regionArgs)).resolves.toMatchObject({
		region,
		surveys,
		studies,
		available: true,
	});
	expect(get.mock.calls).toEqual([
		['/regions/0'],
		['/regions/0/studies'],
		['/regions/0/surveys'],
	]);
});

it('avoids unsupported survey requests on a feed-only deployment', async () => {
	const region = { id: 0, name: 'Tampa Bay', features: ['alerts'] };
	get.mockResolvedValueOnce(region);
	await expect(load(regionArgs)).resolves.toMatchObject({
		region,
		surveys: [],
		studies: [],
		available: false,
	});
	expect(get.mock.calls).toEqual([['/regions/0']]);
});
