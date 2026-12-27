// Component tests, in the `component` vitest project (jsdom).
//
// The behaviour under test is the {#key} on the edit form -- markup, not a
// module. It was a bug found by hand in a real browser: after clearing the end
// time and saving, the old end value stayed in the (disabled) field with the
// checkbox still ticked, so unticking and saving again silently restored an
// end time the server no longer had. Reverting that key leaves every node-
// project test green, which is exactly why this file exists. The stale badge
// in the translations table is markup too, so it is tested here as well.
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen, waitFor, within } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';

const {
	gotoMock,
	patchMock,
	invalidateAllMock,
	postMock,
	putMock,
	deleteMock,
} = vi.hoisted(() => ({
	gotoMock: vi.fn(),
	patchMock: vi.fn(),
	putMock: vi.fn(),
	deleteMock: vi.fn(),
	invalidateAllMock: vi.fn(),
	postMock: vi.fn(),
}));

vi.mock('$app/navigation', () => ({
	goto: gotoMock,
	invalidateAll: invalidateAllMock,
}));
vi.mock('$lib/api', async () => {
	const actual = await vi.importActual<typeof import('$lib/api')>('$lib/api');
	return {
		...actual,
		api: {
			...actual.api,
			patch: patchMock,
			post: postMock,
			put: putMock,
			del: deleteMock,
		},
	};
});

import EditPage from './+page.svelte';
import type { Alert, Region } from '$lib/types';

// No 'pushes' in features: this region does not have the family enabled,
// which keeps the push card out of these tests without stubbing another
// endpoint. (features is also legitimately absent on a list response, but
// this fixture states it explicitly since these tests exercise `GET
// /regions/{id}`'s shape.)
const REGION: Region = {
	id: 1,
	name: 'Puget Sound',
	oba_base_url: '',
	sidecar_base_url: '',
	language: 'en',
	active: true,
	default_agency_id: 'KCM',
	timezone: 'Asia/Kathmandu',
	latitude: null,
	longitude: null,
	oba_api_key: 'none',
	features: ['alerts'],
};

function alert(over: Partial<Alert> = {}): Alert {
	return {
		id: 7,
		region_id: 1,
		agency_id: 'KCM',
		header: 'Bridge out',
		description: '',
		url: '',
		cause: 'CONSTRUCTION',
		effect: 'DETOUR',
		severity: 'WARNING',
		start_time: '2026-08-15T21:00:00Z',
		end_time: '2026-08-16T21:00:00Z',
		published: false,
		is_test: false,
		created_at: '2026-08-01T00:00:00Z',
		// Overridden per call below. Every mutation bumps this server-side --
		// publish and unpublish included, which was confirmed against the
		// running server -- so a fixture that reuses one timestamp across a
		// mutation quietly turns "key on updated_at" into "never remount" and
		// stops the tests telling those two apart.
		updated_at: '2026-08-01T00:00:00Z',
		translations: [],
		...over,
	};
}

/** The same alert as the server would return it after a mutation. */
function afterMutation(over: Partial<Alert> = {}): Alert {
	return alert({ updated_at: '2026-08-01T00:05:00Z', ...over });
}

/**
 * Mounts the page with an `invalidateAll` that behaves like the real one:
 * it resolves only once fresh data is in place.
 *
 * Getting this order right is the whole test. Resolving the mock first and
 * pushing new data afterwards would remount the form from the data it already
 * had, and the assertions would pass or fail for reasons that have nothing to
 * do with the code -- the page would look correct while modelling a sequence
 * SvelteKit never produces.
 */
function mount(initial: Alert, region: Region = REGION) {
	// `user` and `sessionError` reach `data` from the root layout's load;
	// `params` is a sibling prop from the route. PageProps carries all three,
	// so the fixture supplies them rather than casting the shape away.
	const shell = { user: { username: 'admin' }, sessionError: '' };
	const props = (a: Alert) => ({
		// `pushes`/`audience` come from the same load; a region without the
		// 'pushes' feature keeps the push card out of these tests without
		// stubbing another endpoint.
		data: {
			...shell,
			alert: a,
			region,
			pushes: [],
			audience: null,
		},
		params: { region: '1', id: String(a.id) },
	});
	let next = initial;
	invalidateAllMock.mockImplementation(async () => {
		await rerender(props(next));
	});
	const { rerender } = render(EditPage, props(initial));
	return {
		/** What the next re-read of the alert will return. */
		serverWillReturn(a: Alert) {
			next = a;
		},
	};
}

/** The alert form is the first <form> on the page; the second is translations. */
const detailsForm = () =>
	within(document.querySelectorAll('form')[0] as HTMLElement);
const endField = () => detailsForm().getByLabelText(/^End/) as HTMLInputElement;
const headerField = () =>
	detailsForm().getByLabelText(/^Header/) as HTMLInputElement;
const clearBox = () =>
	detailsForm().getByLabelText(/Clear the end time/) as HTMLInputElement;

describe('edit page: the form resynchronises with the server after a save', () => {
	beforeEach(() => {
		patchMock.mockClear();
		invalidateAllMock.mockClear();
	});

	it('preserves unchanged alert times and seconds in the repeated fall-back hour', async () => {
		const user = userEvent.setup();
		const initial = alert({
			start_time: '2026-11-01T09:10:12Z',
			end_time: '2026-11-01T09:40:50Z',
		});
		patchMock.mockResolvedValue(initial);
		mount(initial, { ...REGION, timezone: 'America/Los_Angeles' });
		expect(endField().value).toBe('2026-11-01T01:40');

		await user.type(headerField(), ' in both directions');
		await user.click(screen.getByRole('button', { name: 'Save changes' }));

		const [path, body] = patchMock.mock.calls[0];
		expect(path).toBe('/regions/1/alerts/7');
		expect(body.header).toBe('Bridge out in both directions');
		expect(body).not.toHaveProperty('start_time');
		expect(body).not.toHaveProperty('end_time');
		expect(body).not.toHaveProperty('clear_end_time');
	});

	it('empties the end field and unticks the box once a cleared end time is saved', async () => {
		const user = userEvent.setup();
		patchMock.mockResolvedValue(afterMutation({ end_time: null }));
		const page = mount(alert());
		page.serverWillReturn(afterMutation({ end_time: null }));

		// 2026-08-16T21:00Z is 2026-08-17T02:45 in Kathmandu (+05:45).
		expect(endField().value).toBe('2026-08-17T02:45');

		await user.click(clearBox());
		await user.click(screen.getByRole('button', { name: 'Save changes' }));

		expect(patchMock).toHaveBeenCalledTimes(1);
		const [path, body] = patchMock.mock.calls[0];
		// Region-scoped: the region comes from the route, not a form field.
		expect(path).toBe('/regions/1/alerts/7');
		expect(body.clear_end_time).toBe(true);
		// The API rejects end_time and clear_end_time together.
		expect('end_time' in body).toBe(false);
		expect(invalidateAllMock).toHaveBeenCalledTimes(1);

		// An end time the server no longer holds must not be left sitting in
		// the field, where unticking the box would put it straight back.
		expect(endField().value).toBe('');
		expect(clearBox().checked).toBe(false);
	});

	// The other half of the rule: a mutation that is NOT a save must not
	// remount the form, or pressing Publish would silently discard whatever the
	// operator had typed and not yet saved.
	it('keeps unsaved edits when publishing', async () => {
		const user = userEvent.setup();
		postMock.mockResolvedValue(undefined);
		const page = mount(alert());
		page.serverWillReturn(afterMutation({ published: true }));

		await user.clear(headerField());
		await user.type(headerField(), 'Bridge out, both directions');

		await user.click(screen.getByRole('button', { name: 'Publish' }));
		expect(postMock).toHaveBeenCalledWith('/regions/1/alerts/7/publish');
		// The page itself reflects the server: the button has flipped.
		expect(
			screen.getByRole('button', { name: 'Unpublish' }),
		).toBeInTheDocument();
		// ...but the unsaved edit survives.
		expect(headerField().value).toBe('Bridge out, both directions');
	});
});

describe('edit page: translations table', () => {
	it('badges a stale translation and leaves a fresh one alone', () => {
		mount(
			alert({
				translations: [
					{ language: 'es', header: 'Puente', description: null, stale: true },
					{ language: 'fr', header: 'Pont', description: null, stale: false },
				],
			}),
		);

		const row = (header: string) =>
			within(screen.getByText(header).closest('tr') as HTMLElement);
		const stale = row('Puente').getByText('Stale');
		expect(stale).toBeInTheDocument();
		expect(stale).toHaveClass('stale');
		expect(stale).not.toHaveClass('test');
		expect(row('Pont').queryByText('Stale')).toBeNull();
	});
});

describe('edit page: per-alert transient state resets on navigation', () => {
	it('clears a half-typed translation when navigating to a different alert id', async () => {
		const user = userEvent.setup();
		const page = mount(alert({ id: 7 }));
		const lang = screen.getByPlaceholderText('es') as HTMLInputElement;
		await user.type(lang, 'es');
		expect(lang.value).toBe('es');

		page.serverWillReturn(alert({ id: 8, header: 'Other alert' }));
		await invalidateAllMock();

		expect((screen.getByPlaceholderText('es') as HTMLInputElement).value).toBe(
			'',
		);
	});

	it('keeps a half-typed translation on a same-id reload (invalidateAll)', async () => {
		const user = userEvent.setup();
		const page = mount(alert({ id: 7 }));
		const lang = screen.getByPlaceholderText('es') as HTMLInputElement;
		await user.type(lang, 'es');
		expect(lang.value).toBe('es');

		// Same alert id, fresh object: publish/unpublish, a translation/push
		// change, or a 3s in-flight-push poll re-reads the SAME alert.
		page.serverWillReturn(alert({ id: 7 }));
		await invalidateAllMock();

		expect((screen.getByPlaceholderText('es') as HTMLInputElement).value).toBe(
			'es',
		);
	});
});

describe('edit page: a delayed translation save', () => {
	it.each([false, true])(
		'keeps newer edits (navigate = %s)',
		async (navigate) => {
			const user = userEvent.setup();
			const page = mount(alert({ id: 7 }));
			let finish!: () => void;
			const pending = new Promise<void>((resolve) => {
				finish = resolve;
			});
			putMock.mockReturnValueOnce(pending);
			const button = screen.getByRole('button', { name: 'Save translation' });
			const form = within(button.closest('form')!);
			await user.type(form.getByLabelText('Language'), 'es');
			await user.type(form.getByLabelText('Header'), 'Puente');
			await user.click(button);
			expect(button).toBeDisabled();

			if (navigate) {
				page.serverWillReturn(alert({ id: 8 }));
				await invalidateAllMock();
			}
			const field = form.getByLabelText('Header');
			await user.clear(field);
			await user.type(field, 'Pont');
			const reloadsBeforeSave = invalidateAllMock.mock.calls.length;
			finish();
			await pending;
			await vi.waitFor(() => expect(button).toBeEnabled());
			expect(invalidateAllMock).toHaveBeenCalledTimes(
				reloadsBeforeSave + (navigate ? 0 : 1),
			);
			expect(field).toHaveValue('Pont');
		},
	);
});

describe('edit page: returning to the alert with a pending translation mutation', () => {
	it.each(['save', 'delete'] as const)(
		'refreshes the translation table after %s without clearing the replacement draft',
		async (mutation) => {
			const user = userEvent.setup();
			const spanish = {
				language: 'es',
				header: 'Puente',
				description: null,
				stale: false,
			};
			const initial = alert({
				translations: mutation === 'delete' ? [spanish] : [],
			});
			const page = mount(initial);
			let finish!: () => void;
			const pending = new Promise<void>((resolve) => {
				finish = resolve;
			});
			const save = screen.getByRole('button', { name: 'Save translation' });
			const form = within(save.closest('form')!);

			if (mutation === 'save') {
				putMock.mockReturnValueOnce(pending);
				await user.type(form.getByLabelText('Language'), spanish.language);
				await user.type(form.getByLabelText('Header'), spanish.header);
				await user.click(save);
			} else {
				deleteMock.mockReturnValueOnce(pending);
				const row = screen.getByRole('row', { name: /Puente/ });
				const confirm = vi.spyOn(window, 'confirm').mockReturnValue(true);
				try {
					await user.click(within(row).getByRole('button', { name: 'Delete' }));
				} finally {
					confirm.mockRestore();
				}
			}
			expect(save).toBeDisabled();

			page.serverWillReturn(alert({ id: 8 }));
			await invalidateAllMock();
			page.serverWillReturn(initial);
			await invalidateAllMock();
			await user.type(form.getByLabelText('Language'), 'fr');
			await user.type(form.getByLabelText('Header'), 'Pont');
			page.serverWillReturn(
				afterMutation({ translations: mutation === 'save' ? [spanish] : [] }),
			);

			const reloadsBeforeMutation = invalidateAllMock.mock.calls.length;
			finish();
			await vi.waitFor(() => {
				expect(invalidateAllMock).toHaveBeenCalledTimes(
					reloadsBeforeMutation + 1,
				);
			});
			if (mutation === 'save') {
				expect(await screen.findByText(spanish.header)).toBeInTheDocument();
			} else {
				expect(
					await screen.findByText('No translations yet.'),
				).toBeInTheDocument();
			}
			expect(form.getByLabelText('Language')).toHaveValue('fr');
			expect(form.getByLabelText('Header')).toHaveValue('Pont');
		},
	);
});

it('opens a new draft when the operator copies a saved alert', async () => {
	const user = userEvent.setup();
	postMock.mockClear();
	gotoMock.mockClear();
	postMock.mockResolvedValue(afterMutation({ id: 42, published: false }));
	mount(alert({ published: true }));

	await user.click(screen.getByRole('button', { name: 'Copy as draft' }));

	expect(postMock).toHaveBeenCalledExactlyOnceWith('/regions/1/alerts/7/copy');
	await waitFor(() =>
		expect(gotoMock).toHaveBeenCalledExactlyOnceWith(
			expect.stringMatching(/\/regions\/1\/alerts\/42$/),
		),
	);
});

it('keeps unsaved details when the operator declines to copy', async () => {
	const user = userEvent.setup();
	postMock.mockClear();
	gotoMock.mockClear();
	const confirm = vi.spyOn(window, 'confirm').mockReturnValue(false);
	try {
		mount(alert());
		await user.clear(headerField());
		await user.type(headerField(), 'Unsaved bridge update');
		await user.click(screen.getByRole('button', { name: 'Copy as draft' }));

		expect(confirm).toHaveBeenCalledExactlyOnceWith(
			'Copy the saved alert and discard your unsaved changes?',
		);
		expect(postMock).not.toHaveBeenCalled();
		expect(gotoMock).not.toHaveBeenCalled();
		expect(headerField()).toHaveValue('Unsaved bridge update');
	} finally {
		confirm.mockRestore();
	}
});
