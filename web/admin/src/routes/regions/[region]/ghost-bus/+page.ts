import { api, regionPath } from '$lib/api';
import { toLoadError } from '$lib/loaderror';
import { hasFeature } from '$lib/regions';
import type { Region } from '$lib/types';
import type { PageLoad } from './$types';

interface GhostBusReport {
	id: number;
	route_identifier: string;
	trip_identifier: string;
	stop_identifier: string;
	wait_duration_minutes: number;
	snapshot_status: string;
	created_at: string;
}

export const load: PageLoad = async ({ parent, params, url }) => {
	await parent();
	const filters = {
		since: url.searchParams.get('since') ?? '',
		before: url.searchParams.get('before') ?? '',
	};
	const cursor = url.searchParams.get('cursor') ?? '';
	const dates = new URLSearchParams();
	if (filters.since) dates.set('since', `${filters.since}T00:00:00Z`);
	if (filters.before) dates.set('before', `${filters.before}T00:00:00Z`);
	try {
		const region = await api.get<Region>(regionPath(params.region, ''));
		const available = hasFeature(region, 'ghost_bus_reports');
		if (!available) {
			return {
				region,
				available,
				filters,
				cursor,
				reports: [],
				nextCursor: '',
				csvURL: '',
			};
		}
		const query = new URLSearchParams(dates);
		query.set('limit', '50');
		if (cursor) query.set('cursor', cursor);
		const path = regionPath(params.region, '/ghost_bus_reports');
		const { data: reports, headers } = await api.getWithHeaders<
			GhostBusReport[]
		>(`${path}?${query}`);
		const nextCursor = headers.get('X-Sidecar-Next-Cursor') ?? '';
		const csvURL = `/api/admin/v1${path}.csv${dates.size ? `?${dates}` : ''}`;
		return { region, available, filters, cursor, reports, nextCursor, csvURL };
	} catch (err) {
		toLoadError(err);
	}
};
