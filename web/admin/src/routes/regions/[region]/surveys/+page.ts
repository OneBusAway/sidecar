import { api, regionPath } from '$lib/api';
import { toLoadError } from '$lib/loaderror';
import { hasFeature } from '$lib/regions';
import type { Region } from '$lib/types';
import type { PageLoad } from './$types';

interface Study {
	id: number;
	name: string;
}

interface Survey {
	id: number;
	study_id: number;
	name: string;
	available: boolean;
	start_date: string | null;
	end_date: string | null;
	response_count: number;
}

export const load: PageLoad = async ({ parent, params }) => {
	await parent();
	try {
		const region = await api.get<Region>(regionPath(params.region, ''));
		const available = hasFeature(region, 'surveys');
		if (!available) return { region, available, studies: [], surveys: [] };
		const [studies, surveys] = await Promise.all([
			api.get<Study[]>(regionPath(params.region, '/studies')),
			api.get<Survey[]>(regionPath(params.region, '/surveys')),
		]);
		return { region, available, studies, surveys };
	} catch (err) {
		toLoadError(err);
	}
};
