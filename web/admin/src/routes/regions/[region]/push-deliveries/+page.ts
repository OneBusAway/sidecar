import { api, regionPath } from '$lib/api';
import { toLoadError } from '$lib/loaderror';
import { hasFeature } from '$lib/regions';
import type { Region } from '$lib/types';
import type { PageLoad } from './$types';

interface Delivery {
	id: number;
	kind: string;
	platform: string;
	apns_environment?: string;
	status: string;
	error_message: string;
	token_suffix: string;
	created_at: string;
}

const pageSize = 50;

export const load: PageLoad = async ({ parent, params, url }) => {
	await parent();
	const filters = {
		q: url.searchParams.get('q')?.trim() ?? '',
		status: url.searchParams.get('status') ?? '',
		platform: url.searchParams.get('platform') ?? '',
		kind: url.searchParams.get('kind') ?? '',
		apns_environment: url.searchParams.get('apns_environment') ?? '',
	};
	const query = new URLSearchParams();
	for (const [name, value] of Object.entries(filters)) {
		if (value) query.set(name, value);
	}
	const rawOffset = Number(url.searchParams.get('offset') ?? 0);
	const offset =
		Number.isSafeInteger(rawOffset) && rawOffset >= 0 ? rawOffset : 0;
	try {
		const region = await api.get<Region>(regionPath(params.region, ''));
		const available = hasFeature(region, 'push_deliveries');
		const common = {
			region,
			filters,
			available,
			offset,
			pageSize,
			query: query.toString(),
		};
		if (!available) {
			return { ...common, rows: [], hasNext: false, csvURL: null };
		}
		const path = regionPath(region.id, '/push_deliveries');
		const suffix = query.size ? `?${query}` : '';
		const csvURL = `/api/admin/v1${path}.csv${suffix}`;
		query.set('limit', String(pageSize + 1));
		query.set('offset', String(offset));
		const rows = await api.get<Delivery[]>(`${path}?${query}`);
		return {
			...common,
			rows: rows.slice(0, pageSize),
			hasNext: rows.length > pageSize,
			csvURL,
		};
	} catch (err) {
		toLoadError(err);
	}
};
