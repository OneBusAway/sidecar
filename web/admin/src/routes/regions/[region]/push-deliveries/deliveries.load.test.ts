import { beforeEach, expect, it, vi } from 'vitest';
import { load } from './+page';

const { getMock } = vi.hoisted(() => ({ getMock: vi.fn() }));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return { ...actual, api: { ...actual.api, get: getMock } };
});

const region = {
	id: 0,
	name: 'Tampa Bay',
	timezone: 'America/New_York',
	features: ['push_deliveries'],
};

const call = (query: string) =>
	load({
		parent: () => Promise.resolve({}),
		params: { region: '0' },
		url: new URL(
			`https://sidecar.example/admin/regions/0/push-deliveries${query}`,
		),
	} as never);

beforeEach(() => {
	getMock.mockReset();
});

it('loads a filtered page and keeps paging out of the CSV download', async () => {
	const rows = Array.from({ length: 51 }, (_, id) => ({ id }));
	getMock.mockResolvedValueOnce(region).mockResolvedValueOnce(rows);

	const result = await call(
		'?status=failed&apns_environment=sandbox&offset=50',
	);
	expect(getMock).toHaveBeenCalledWith('/regions/0');
	expect(getMock).toHaveBeenCalledWith(
		'/regions/0/push_deliveries?status=failed&apns_environment=sandbox&limit=51&offset=50',
	);
	expect(result).toMatchObject({
		rows: rows.slice(0, 50),
		hasNext: true,
		offset: 50,
		csvURL:
			'/api/admin/v1/regions/0/push_deliveries.csv?status=failed&apns_environment=sandbox',
	});
});

it('skips the history request when the region does not offer it', async () => {
	getMock.mockResolvedValue({ ...region, features: [] });
	await expect(call('')).resolves.toMatchObject({
		available: false,
		rows: [],
		csvURL: null,
	});
	expect(getMock).toHaveBeenCalledTimes(1);
});
