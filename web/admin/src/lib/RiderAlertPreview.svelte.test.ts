import { expect, it } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import RiderAlertPreview from './RiderAlertPreview.svelte';

it('shows the rendered expiry and only the texts in the rider feed', async () => {
	const user = userEvent.setup();
	const epoch = (iso: string) => String(Date.parse(iso) / 1000);
	render(RiderAlertPreview, {
		timezone: 'Asia/Kathmandu',
		feed: {
			entity: [
				{
					alert: {
						activePeriod: [
							{
								start: epoch('2026-08-15T00:00:00Z'),
								end: epoch('2026-08-15T08:00:00Z'),
							},
						],
						informedEntity: [{ agencyId: 'KCM' }],
						headerText: {
							translation: [{ language: 'en', text: 'Bridge closure' }],
						},
						descriptionText: {
							translation: [
								{ language: 'en', text: 'Use Pine Street' },
								{ language: 'es', text: 'Usa Pine Street' },
							],
						},
					},
				},
			],
		},
	});

	await user.click(screen.getByText('Preview saved rider feed'));

	expect(screen.getByText('KCM')).toBeVisible();
	expect(
		screen.getByText('2026-08-15 05:45 to 2026-08-15 13:45'),
	).toBeVisible();
	expect(screen.getByText('Bridge closure')).toHaveAttribute('lang', 'en');
	expect(screen.getByText('Usa Pine Street')).toHaveAttribute('lang', 'es');
	expect(screen.queryByText('Header (es)')).toBeNull();
});
