import { beforeEach, expect, it, vi } from 'vitest';

const { get, getWithHeaders } = vi.hoisted(() => ({
	get: vi.fn(),
	getWithHeaders: vi.fn(),
}));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return { ...actual, api: { ...actual.api, get, getWithHeaders } };
});

import { load } from './+page';

const args = (query = '') =>
	({
		params: { region: '0' },
		parent: async () => ({}),
		url: new URL(`https://example.test/admin/regions/0/ghost-bus${query}`),
	}) as Parameters<typeof load>[0];

beforeEach(() => {
	get.mockReset();
	getWithHeaders.mockReset();
});

it('keeps the reporting period across cursor pages and the complete CSV export', async () => {
	get.mockResolvedValueOnce({ id: 0, features: ['ghost_bus_reports'] });
	const reports = [{ id: 16, snapshot_status: 'captured' }];
	getWithHeaders.mockResolvedValueOnce({
		data: reports,
		headers: new Headers({ 'X-Sidecar-Next-Cursor': 'next+70=' }),
	});
	const result = await load(
		args('?since=2026-12-01&before=2026-12-19&cursor=p+%2B%3D'),
	);

	expect(getWithHeaders).toHaveBeenCalledWith(
		'/regions/0/ghost_bus_reports?since=2026-12-01T00%3A00%3A00Z&before=2026-12-19T00%3A00%3A00Z&limit=50&cursor=p+%2B%3D',
	);
	expect(result).toMatchObject({
		reports,
		nextCursor: 'next+70=',
		csvURL:
			'/api/admin/v1/regions/0/ghost_bus_reports.csv?since=2026-12-01T00%3A00%3A00Z&before=2026-12-19T00%3A00%3A00Z',
	});
});

it('does not fetch reports from a deployment without the feature', async () => {
	get.mockResolvedValueOnce({ id: 0, features: [] });
	await expect(load(args())).resolves.toMatchObject({
		available: false,
		reports: [],
	});
	expect(getWithHeaders).not.toHaveBeenCalled();
});
