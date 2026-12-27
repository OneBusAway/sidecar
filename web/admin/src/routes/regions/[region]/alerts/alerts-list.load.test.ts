import { expect, it, vi } from 'vitest';

const { get } = vi.hoisted(() => ({ get: vi.fn() }));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return { ...actual, api: { ...actual.api, get } };
});

import { load } from './+page';

it('uses the URL filters when requesting a region’s alerts', async () => {
	get.mockResolvedValueOnce([]).mockResolvedValueOnce({ id: 0 });
	const url = new URL(
		'https://example.test/admin/regions/0/alerts?q=+Pine+%26+Fourth+&status=published&test=false',
	);
	const result = await load({
		parent: async () => ({}),
		params: { region: '0' },
		url,
	} as Parameters<typeof load>[0]);

	expect(get.mock.calls).toEqual([
		['/regions/0/alerts?q=Pine+%26+Fourth&status=published&test=false'],
		['/regions/0'],
	]);
	expect(result).toMatchObject({
		filters: { q: 'Pine & Fourth', status: 'published', test: 'false' },
	});
});
