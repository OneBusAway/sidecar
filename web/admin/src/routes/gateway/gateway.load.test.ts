import { beforeEach, expect, it, vi } from 'vitest';
import { ApiError } from '$lib/api';
import { load } from './+page';

const { getMock } = vi.hoisted(() => ({ getMock: vi.fn() }));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return { ...actual, api: { ...actual.api, get: getMock } };
});

const call = () =>
	load({
		parent: () => Promise.resolve({}),
		depends: () => undefined,
	} as never);

beforeEach(() => {
	getMock.mockReset();
});

it('reads the current gateway status through the admin API', async () => {
	const gateway = { up: true, queue_usage: 0 };
	getMock.mockResolvedValue(gateway);

	await expect(call()).resolves.toEqual({ gateway });
	expect(getMock).toHaveBeenCalledWith('/gateway');
});

it('renders the monitoring-disabled state if the optional endpoint is missing', async () => {
	getMock.mockRejectedValue(new ApiError(404, 'Not Found'));
	await expect(call()).resolves.toEqual({ gateway: null });
});

it('keeps the error status when gateway monitoring cannot read its state', async () => {
	getMock.mockRejectedValue(new ApiError(500, 'Database unavailable'));
	await expect(call()).rejects.toMatchObject({ status: 500 });
});
