import { expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/svelte';
import GatewayPage from './+page.svelte';

it('shows the current gateway state, probe time, and zero-valued metrics', () => {
	const checkedAt = '2026-12-27T10:00:00Z';
	render(GatewayPage, {
		data: {
			gateway: {
				up: true,
				checked_at: checkedAt,
				uptime_24h: 0.95,
				busy_workers: 1,
				queue_usage: 0,
				totals: {
					ios_success: 42,
					ios_error: 0,
					android_success: 27,
					android_error: 1,
				},
			},
		},
	} as never);

	expect(
		screen.getByRole('heading', { name: 'Push gateway' }),
	).toBeInTheDocument();
	expect(screen.getByText('Available')).toBeInTheDocument();
	expect(screen.getByText(checkedAt)).toHaveAttribute('datetime', checkedAt);
	expect(screen.getByText('95%')).toBeInTheDocument();
	expect(
		within(screen.getByRole('table')).getByRole('row', { name: /iOS 42 0/ }),
	).toBeInTheDocument();
	const queue = screen.getByText('Queue usage').closest('div') as HTMLElement;
	expect(within(queue).getByText('0')).toBeInTheDocument();
});

it('shows an older observation without treating unreported metrics as zeros', () => {
	render(GatewayPage, {
		data: {
			gateway: {
				up: null,
				checked_at: '2026-12-27T08:00:00Z',
				uptime_24h: null,
				busy_workers: null,
				queue_usage: null,
				totals: null,
			},
		},
	} as never);

	expect(screen.getByText('Status unknown')).toBeInTheDocument();
	expect(screen.getByText('2026-12-27T08:00:00Z')).toBeInTheDocument();
	const queue = screen.getByText('Queue usage').closest('div') as HTMLElement;
	expect(within(queue).getByText('Unknown')).toBeInTheDocument();
	expect(screen.queryByRole('table')).toBeNull();
});

it('shows a useful state when gateway monitoring is disabled', () => {
	render(GatewayPage, { data: { gateway: null } } as never);
	expect(
		screen.getByText(
			'Push gateway monitoring is unavailable on this deployment.',
		),
	).toBeInTheDocument();
});
