import { expect, it } from 'vitest';
import { fireEvent, render, screen, within } from '@testing-library/svelte';
import SurveyConsole from './+page.svelte';

it('shows a study’s response counts and regional export links', async () => {
	const questionnaire = {
		available: false,
		start_date: null,
		end_date: null,
	};
	render(SurveyConsole, {
		data: {
			region: { id: 0, name: 'Tampa Bay', timezone: '' },
			available: true,
			studies: [
				{ id: 7, name: 'Rider research' },
				{ id: 8, name: 'Accessibility' },
			],
			surveys: [
				{
					...questionnaire,
					id: 30,
					study_id: 7,
					name: 'Spring riders',
					response_count: 13,
				},
				{
					...questionnaire,
					id: 31,
					study_id: 8,
					name: 'Stop access',
					response_count: 4,
				},
			],
		},
	} as never);

	const table = screen.getByRole('table', { name: 'Surveys' });
	expect(within(table).getByText('13')).toBeInTheDocument();
	expect(
		screen.getByRole('link', { name: 'Download responses for Spring riders' }),
	).toHaveAttribute('href', '/api/admin/v1/regions/0/surveys/30/responses.csv');
	await fireEvent.change(screen.getByLabelText('Study'), {
		target: { value: '8' },
	});
	expect(within(table).queryByText('Spring riders')).not.toBeInTheDocument();
	expect(within(table).getByText('Stop access')).toBeInTheDocument();
});
