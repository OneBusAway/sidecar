import { expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/svelte';
import GhostBusReports from './+page.svelte';

it('shows reports and keeps the selected period in page and export links', () => {
	const csvURL =
		'/api/admin/v1/regions/0/ghost_bus_reports.csv?since=2026-12-01T00%3A00%3A00Z';
	render(GhostBusReports, {
		data: {
			region: { id: 0, name: 'Tampa Bay', timezone: '' },
			available: true,
			filters: { since: '2026-12-01', before: '' },
			cursor: 'current',
			nextCursor: 'next+page',
			csvURL,
			reports: [
				{
					id: 19,
					created_at: '2026-12-13T09:00:00Z',
					route_identifier: '99',
					trip_identifier: 'trip-fixture',
					stop_identifier: 'stop-fixture',
					wait_duration_minutes: 9,
					snapshot_status: 'captured',
				},
			],
		},
	} as never);
	const table = screen.getByRole('table', { name: 'Ghost bus reports' });
	expect(within(table).getByText('stop-fixture')).toBeInTheDocument();
	expect(within(table).getByText('Captured')).toBeInTheDocument();
	expect(screen.getByRole('link', { name: 'Download CSV' })).toHaveAttribute(
		'href',
		csvURL,
	);
	expect(screen.getByRole('link', { name: 'First page' })).toHaveAttribute(
		'href',
		'/admin/regions/0/ghost-bus?since=2026-12-01',
	);
	expect(screen.getByRole('link', { name: 'Next page' })).toHaveAttribute(
		'href',
		'/admin/regions/0/ghost-bus?since=2026-12-01&cursor=next%2Bpage',
	);
});
