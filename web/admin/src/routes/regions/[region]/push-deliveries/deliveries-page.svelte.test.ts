import { expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/svelte';
import DeliveryHistory from './+page.svelte';

it('shows the filtered delivery and preserves the filters while paging and exporting', () => {
	const query = 'status=failed&apns_environment=sandbox';
	const csvURL = `/api/admin/v1/regions/0/push_deliveries.csv?${query}`;
	render(DeliveryHistory, {
		data: {
			region: { id: 0, name: 'Tampa Bay', timezone: '' },
			available: true,
			filters: {
				q: '',
				status: 'failed',
				kind: '',
				platform: '',
				apns_environment: 'sandbox',
			},
			offset: 50,
			pageSize: 50,
			query,
			csvURL,
			hasNext: true,
			rows: [
				{
					id: 91,
					kind: 'alarm',
					platform: 'ios',
					apns_environment: 'sandbox',
					status: 'failed',
					error_message: 'BadDeviceToken',
					token_suffix: 'abc12345',
					created_at: '2026-12-27T10:00:00Z',
				},
			],
		},
	} as never);

	const table = screen.getByRole('table', { name: 'Push deliveries' });
	expect(within(table).getByText('BadDeviceToken')).toBeInTheDocument();
	expect(within(table).getByText('abc12345')).toBeInTheDocument();
	expect(screen.getByRole('link', { name: 'Download CSV' })).toHaveAttribute(
		'href',
		csvURL,
	);
	expect(screen.getByRole('link', { name: 'Previous page' })).toHaveAttribute(
		'href',
		`/admin/regions/0/push-deliveries?${query}`,
	);
	expect(screen.getByRole('link', { name: 'Next page' })).toHaveAttribute(
		'href',
		`/admin/regions/0/push-deliveries?${query}&offset=100`,
	);
});
