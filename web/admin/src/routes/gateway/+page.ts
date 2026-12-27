import { api, ApiError } from '$lib/api';
import { toLoadError } from '$lib/loaderror';
import type { PageLoad } from './$types';

interface GatewayStatus {
	up: boolean | null;
	checked_at: string | null;
	uptime_24h: number | null;
	busy_workers: number | null;
	queue_usage: number | null;
	totals: {
		ios_success: number;
		ios_error: number;
		android_success: number;
		android_error: number;
	} | null;
}

export const load: PageLoad = async ({ parent, depends }) => {
	await parent();
	depends('sidecar:gateway');
	try {
		return { gateway: await api.get<GatewayStatus>('/gateway') };
	} catch (err) {
		// The API does not register this endpoint when probing is disabled.
		if (err instanceof ApiError && err.status === 404) {
			return { gateway: null };
		}
		toLoadError(err);
	}
};
