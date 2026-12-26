<script lang="ts">
	import { goto, invalidateAll } from '$app/navigation';
	import { resolve } from '$app/paths';
	import AlertForm from '$lib/AlertForm.svelte';
	import RiderAlertPreview from '$lib/RiderAlertPreview.svelte';
	import { api, ApiError, regionPath } from '$lib/api';
	import {
		alertBadges,
		buildPatchPayload,
		buildTranslationPayload,
		formatInstantForRegion,
		type AlertFormValues,
	} from '$lib/alerts';
	import { hasFeature } from '$lib/regions';
	import {
		audienceOptions,
		isInFlight,
		progressLabel,
		sendButtonLabel,
		sendConfirmMessage,
		statusTone,
	} from '$lib/pushes';
	import type { Alert, PushAudienceKind, Translation } from '$lib/types';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	const alert = $derived(data.alert);
	const zone = $derived(data.region.timezone);

	/** The path to this alert, region-scoped. Every mutation below goes here. */
	const alertPath = $derived(regionPath(data.region.id, `/alerts/${alert.id}`));

	let actionError = $state('');
	let busy = $state(false);

	/**
	 * Bumped after a successful save, and used with the alert id to key the
	 * form (see the {#key} below).
	 *
	 * The form is an editing buffer, so it cannot simply re-derive from the
	 * loaded alert -- that would discard whatever the operator had typed the
	 * instant any other action refetched. But it must not outlive a save
	 * either: clearing the end time leaves the old end sitting in the (now
	 * disabled) field, so unticking the box and saving again would quietly put
	 * it back. Remounting on save, and only on save, is what keeps the buffer
	 * and the server agreeing without throwing away unsaved work.
	 */
	let savedRevision = $state(0);
	let detailsForm = $state<ReturnType<typeof AlertForm>>();

	function message(err: unknown, fallback: string): string {
		if (err instanceof ApiError) return err.message;
		if (err instanceof Error) return err.message;
		return fallback;
	}

	/**
	 * Every mutation re-reads the alert instead of patching local state from
	 * the response. Staleness is computed server-side against the alert's
	 * CURRENT English text, so editing a header legitimately drops that
	 * alert's translations out of the rider feed -- an optimistic local update
	 * would keep showing them as live.
	 */
	async function reload() {
		await invalidateAll();
	}

	async function setPublished(published: boolean) {
		busy = true;
		actionError = '';
		try {
			await api.post(`${alertPath}/${published ? 'publish' : 'unpublish'}`);
			await reload();
		} catch (err) {
			actionError = message(err, 'could not change published state');
		} finally {
			busy = false;
		}
	}

	async function copyAsDraft() {
		if (
			detailsForm?.hasUnsavedChanges() &&
			!confirm('Copy the saved alert and discard your unsaved changes?')
		) {
			return;
		}
		busy = true;
		actionError = '';
		try {
			const copy = await api.post<Alert>(`${alertPath}/copy`);
			await goto(
				resolve('/regions/[region]/alerts/[id]', {
					region: String(copy.region_id),
					id: String(copy.id),
				}),
			);
		} catch (err) {
			actionError = message(err, 'could not copy alert as a draft');
		} finally {
			busy = false;
		}
	}

	async function remove() {
		if (
			!confirm(
				`Delete alert #${alert.id} (“${alert.header}”)? This cannot be undone.`,
			)
		) {
			return;
		}
		busy = true;
		actionError = '';
		try {
			await api.del(alertPath);
		} catch (err) {
			actionError = message(err, 'could not delete this alert');
			busy = false;
			return;
		}
		// No reload here: the alert is gone, so re-reading it would 404 and
		// replace a successful delete with an error page.
		await goto(
			resolve('/regions/[region]/alerts', { region: String(data.region.id) }),
		);
	}

	// Thrown errors reach the form's own banner, which is where the server's
	// wording belongs.
	async function save(
		values: AlertFormValues,
		timezone: string,
		initialValues: AlertFormValues,
	) {
		await api.patch<Alert>(
			alertPath,
			buildPatchPayload(values, timezone, initialValues),
		);
		await reload();
		savedRevision += 1;
	}

	function blankTranslation() {
		return {
			language: '',
			header: '',
			description: '',
			error: '',
			busy: false,
		};
	}
	let translation = $state(blankTranslation());

	function edit(t: Translation) {
		translation.language = t.language;
		// null means "this field has no translation", which is not the same as
		// a translation whose text is empty -- but a textarea can only hold a
		// string, so both arrive as ''. buildTranslationPayload then omits an
		// untouched empty field, leaving whatever the server has alone.
		translation.header = t.header ?? '';
		translation.description = t.description ?? '';
	}

	async function saveTranslation(event: SubmitEvent) {
		event.preventDefault();
		const submittedAlertPath = alertPath;
		const draft = translation;
		draft.busy = true;
		draft.error = '';
		const { language, header, description } = draft;
		try {
			await api.put(
				`${submittedAlertPath}/translations/${encodeURIComponent(language.trim())}`,
				buildTranslationPayload(header, description),
			);
			// An operator can leave and return to this alert while the request
			// is pending. Refresh its table and preserve the replacement draft.
			if (submittedAlertPath !== alertPath) return;
			await reload();
			if (
				draft === translation &&
				draft.language === language &&
				draft.header === header &&
				draft.description === description
			) {
				draft.language = '';
				draft.header = '';
				draft.description = '';
			}
		} catch (err) {
			draft.error = message(err, 'could not save this translation');
		} finally {
			draft.busy = false;
		}
	}

	async function removeTranslation(language: string) {
		if (!confirm(`Delete the ${language} translation of alert #${alert.id}?`)) {
			return;
		}
		const submittedAlertPath = alertPath;
		const draft = translation;
		draft.busy = true;
		draft.error = '';
		try {
			await api.del(
				`${submittedAlertPath}/translations/${encodeURIComponent(language)}`,
			);
			// DELETE answers 204, so the alert has to be re-read to find out
			// what is left.
			if (submittedAlertPath === alertPath) await reload();
		} catch (err) {
			draft.error = message(err, 'could not delete this translation');
		} finally {
			draft.busy = false;
		}
	}

	// --- Push notification (design spec §2.10) -------------------------------

	/**
	 * Whether this deployment registered the push family for this region. The
	 * "not configured" card state renders from this, not from a swallowed 404:
	 * a genuinely missing alert is already fatal to the page (it 404s the
	 * alert fetch itself, above), so a 404 reaching the push routes can only
	 * mean the routes are not there.
	 */
	const pushesConfigured = $derived(hasFeature(data.region, 'pushes'));

	let pushError = $state('');
	let pushBusy = $state(false);
	/**
	 * The audience the operator picked, or null for "hasn't picked one".
	 *
	 * The default lives in `chosenAudience` rather than here, so that it
	 * follows the server: a stored 'all' would go stale the moment the alert is
	 * edited into a test alert, and 'all' is then an audience the API refuses.
	 */
	let pushAudience = $state<PushAudienceKind | null>(null);

	/**
	 * Reset per-alert transient state when navigating between alerts.
	 * SvelteKit reuses this component across /regions/[region]/alerts/[id]
	 * navigations, and only <AlertForm> is inside {#key}; these $state
	 * would otherwise persist from the previous alert (a stale error banner,
	 * a half-typed translation, or a chosen push audience on a different
	 * alert). `alertId` is a separate primitive $derived, so the effect
	 * re-runs ONLY when the id actually changes -- not on every
	 * invalidateAll() reload that hands back a new alert object with the
	 * same id (publish/unpublish, translation/push updates, the in-flight
	 * push poll), which would otherwise wipe in-progress edits. The writes
	 * don't re-trigger. (Here, not inside {#key}, because {#key}
	 * re-creates only its contents, not this component's script-level
	 * $state.)
	 */
	const alertId = $derived(alert.id);
	$effect(() => {
		void alertId; // re-run only when the id actually changes
		actionError = '';
		translation = blankTranslation();
		pushError = '';
		pushAudience = null;
	});

	const pushOptions = $derived(
		data.audience === null ? [] : audienceOptions(data.audience),
	);
	/**
	 * What Send actually sends: the operator's choice when it is still on
	 * offer, else the first option -- 'all' normally, 'test' when the server
	 * says this alert's audience is forced.
	 */
	const chosenAudience = $derived(
		pushOptions.find((o) => o.value === pushAudience)?.value ??
			pushOptions[0]?.value ??
			'test',
	);
	/**
	 * True while any push may still change. It disables Send -- the API allows
	 * only one push in flight per alert -- and drives the poll below.
	 */
	const pushInFlight = $derived(data.pushes.some(isInFlight));

	/**
	 * A queued push is handed to a dispatcher that ticks every 15 seconds and
	 * then reports progress as it batches, so the counts move without anything
	 * happening in this tab. Polling stops the moment nothing is in flight,
	 * which is what keeps an idle alert page from re-reading forever.
	 */
	$effect(() => {
		if (!pushInFlight) return;
		let pending = false;
		const timer = setInterval(async () => {
			if (pending) return;
			pending = true;
			try {
				await invalidateAll();
			} catch {
				// A background refresh can fail temporarily; retry on the next tick.
			} finally {
				pending = false;
			}
		}, 3000);
		return () => clearInterval(timer);
	});

	async function sendPush() {
		if (
			data.audience === null ||
			!confirm(sendConfirmMessage(chosenAudience, data.audience))
		) {
			return;
		}
		pushBusy = true;
		pushError = '';
		try {
			await api.post(`${alertPath}/pushes`, { audience: chosenAudience });
			// 202 carries the new push, but the history is re-read anyway: the
			// dispatcher may already have moved it on, and the response is a
			// snapshot of the instant it was inserted.
			await reload();
		} catch (err) {
			pushError = message(err, 'could not queue the push');
		} finally {
			pushBusy = false;
		}
	}

	async function cancelPush(id: number) {
		if (!confirm(`Cancel push #${id}? Notifications already sent stay sent.`)) {
			return;
		}
		pushBusy = true;
		pushError = '';
		try {
			await api.del(`${alertPath}/pushes/${id}`);
			// 204, and a cancel races the dispatcher (409 once the push has
			// finished), so the real status only comes from re-reading.
			await reload();
		} catch (err) {
			pushError = message(err, 'could not cancel this push');
		} finally {
			pushBusy = false;
		}
	}
</script>

<div class="head">
	<h1>Alert #{alert.id}</h1>
	<span class="badges">
		{#each alertBadges(alert) as badge (badge.tone)}
			<span class="badge {badge.tone}">{badge.label}</span>
		{/each}
	</span>
</div>

<dl class="meta">
	<dt>Region</dt>
	<dd>{data.region.name} (#{data.region.id})</dd>
	<dt>Starts</dt>
	<dd>
		{formatInstantForRegion(alert.start_time, zone)}
		<span class="zone">{zone === '' ? 'UTC' : zone}</span>
	</dd>
	<dt>Ends</dt>
	<dd>
		{#if alert.end_time === null}
			<span class="zone">no end time (feed default duration applies)</span>
		{:else}
			{formatInstantForRegion(alert.end_time, zone)}
			<span class="zone">{zone === '' ? 'UTC' : zone}</span>
		{/if}
	</dd>
	<dt>Updated</dt>
	<dd>{alert.updated_at}</dd>
</dl>

{#if alert.feed_preview}
	<RiderAlertPreview feed={alert.feed_preview} timezone={zone} />
{/if}

{#if actionError}<p class="error" role="alert">{actionError}</p>{/if}

<div class="actions">
	<button
		type="button"
		disabled={busy}
		onclick={() => setPublished(!alert.published)}
	>
		{alert.published ? 'Unpublish' : 'Publish'}
	</button>
	<button type="button" disabled={busy} onclick={copyAsDraft}>
		Copy as draft
	</button>
	<button type="button" class="danger" disabled={busy} onclick={remove}>
		Delete
	</button>
	<a
		href={resolve('/regions/[region]/alerts', {
			region: String(data.region.id),
		})}
	>
		Back to alerts
	</a>
</div>

<section class="card">
	<h2>Push notification</h2>

	{#if !pushesConfigured}
		<p class="note">
			Push notifications are not configured on this server (no gorush URL).
		</p>
	{:else}
		{#if pushError}<p class="error" role="alert">{pushError}</p>{/if}

		{#if data.audience?.messages}
			<details>
				<summary>Preview notification</summary>
				<table>
					<thead>
						<tr>
							<th>Language</th>
							<th>Title</th>
							<th>Message</th>
						</tr>
					</thead>
					<tbody>
						{#each Object.entries(data.audience.messages) as [language, message] (language)}
							<tr>
								<td>{language}</td>
								<td>{message.title}</td>
								<td>{message.body}</td>
							</tr>
						{/each}
					</tbody>
				</table>
			</details>
		{/if}

		{#if !alert.published}
			<p class="note">Publish the alert to send it as a push notification.</p>
		{:else if data.audience?.forced_test}
			<p class="note">
				This is a test alert, so the only audience on offer is {pushOptions[0]
					.label}. The API refuses any other audience for it.
			</p>
		{:else}
			<fieldset>
				<legend>Audience</legend>
				{#each pushOptions as option (option.value)}
					<label class="radio">
						<input
							type="radio"
							name="push-audience"
							value={option.value}
							checked={chosenAudience === option.value}
							onchange={() => (pushAudience = option.value)}
						/>
						{option.label}
					</label>
				{/each}
			</fieldset>
		{/if}

		<div class="actions">
			<button
				type="button"
				disabled={!alert.published || pushBusy || pushInFlight}
				onclick={sendPush}
			>
				{data.audience === null
					? 'Send push'
					: sendButtonLabel(chosenAudience, data.audience)}
			</button>
			{#if pushInFlight}
				<span class="zone">A push is in flight; the counts refresh here.</span>
			{/if}
		</div>

		{#if data.pushes.length === 0}
			<p class="empty">This alert has never been pushed.</p>
		{:else}
			<table>
				<thead>
					<tr>
						<th>Push</th>
						<th>Status</th>
						<th>Audience</th>
						<th>Progress</th>
						<th>Queued</th>
						<th>Errors</th>
						<th></th>
					</tr>
				</thead>
				<tbody>
					{#each data.pushes as push (push.id)}
						<tr>
							<td>#{push.id}</td>
							<td>
								<span class="badge {statusTone(push.status)}"
									>{push.status}</span
								>
							</td>
							<td>{push.audience}</td>
							<td>{progressLabel(push)}</td>
							<td>{formatInstantForRegion(push.created_at, zone)}</td>
							<td>
								{#if push.last_error}<div class="err">
										{push.last_error}
									</div>{/if}
								{#each push.failure_reasons as reason (reason.reason)}
									<div class="zone">{reason.reason} ({reason.count})</div>
								{/each}
								{#if !push.last_error && push.failure_reasons.length === 0}
									—
								{/if}
							</td>
							<td class="rowactions">
								{#if isInFlight(push)}
									<button
										type="button"
										class="danger"
										disabled={pushBusy}
										onclick={() => cancelPush(push.id)}
									>
										Cancel
									</button>
								{/if}
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		{/if}
	{/if}
</section>

<h2>Details</h2>

<!--
	Keyed on the id and the save counter, not on updated_at: remounting after
	EVERY mutation would throw away whatever the operator had typed but not yet
	saved the moment they hit Publish, while never remounting leaves the buffer
	disagreeing with the server after a save. A different alert needs a fresh
	form too, which the id covers.
-->
{#key `${alert.id}:${savedRevision}`}
	<AlertForm
		bind:this={detailsForm}
		region={data.region}
		initial={alert}
		submitLabel="Save changes"
		onsubmit={save}
	/>
{/key}

<h2>Translations</h2>

<p class="note">
	A translation is withheld from the rider feed once the English text it was
	written against changes — riders get accurate English rather than stale
	translated text. Editing the header or description above therefore drops that
	field's translations from the feed until they are saved again.
</p>

{#if alert.translations.length === 0}
	<p class="empty">No translations yet.</p>
{:else}
	<table>
		<thead>
			<tr>
				<th>Language</th>
				<th>Header</th>
				<th>Description</th>
				<th></th>
			</tr>
		</thead>
		<tbody>
			{#each alert.translations as t (t.language)}
				<tr>
					<td>
						{t.language}
						{#if t.stale}<span class="badge stale">Stale</span>{/if}
					</td>
					<td>{t.header ?? '—'}</td>
					<td>{t.description ?? '—'}</td>
					<td class="rowactions">
						<button
							type="button"
							disabled={translation.busy}
							onclick={() => edit(t)}
						>
							Edit
						</button>
						<button
							type="button"
							class="danger"
							disabled={translation.busy}
							onclick={() => removeTranslation(t.language)}
						>
							Delete
						</button>
					</td>
				</tr>
			{/each}
		</tbody>
	</table>
{/if}

<form onsubmit={saveTranslation}>
	{#if translation.error}<p class="error" role="alert">
			{translation.error}
		</p>{/if}
	<label>
		Language
		<input bind:value={translation.language} placeholder="es" required />
	</label>
	<label>
		Header
		<textarea bind:value={translation.header} rows="2"></textarea>
	</label>
	<label>
		Description
		<textarea bind:value={translation.description} rows="3"></textarea>
	</label>
	<p class="note">
		A field left blank is left alone rather than stored as an empty translation.
		Leave both blank and the server will say so.
	</p>
	<div class="actions">
		<button disabled={translation.busy}>Save translation</button>
	</div>
</form>

<style>
	.head {
		display: flex;
		align-items: center;
		gap: 1rem;
	}

	.badge {
		display: inline-block;
		margin-right: 0.35rem;
		padding: 0.1rem 0.5rem;
		border-radius: 999px;
		font-size: 0.8rem;
		font-weight: 600;
	}

	.badge.published {
		background: #d8f3dc;
		color: #1b4332;
	}

	.badge.draft {
		background: #e4e7ea;
		color: #3d454d;
	}

	.badge.test {
		background: #fdecc8;
		color: #6b4b00;
	}

	.badge.stale {
		background: transparent;
		color: #6b4b00;
		box-shadow: inset 0 0 0 1px #6b4b00;
	}

	.meta {
		display: grid;
		grid-template-columns: max-content 1fr;
		gap: 0.25rem 1rem;
		margin: 0 0 1.25rem;
	}

	.meta dt {
		font-weight: 600;
		color: #5a6570;
	}

	.meta dd {
		margin: 0;
	}

	.zone {
		font-size: 0.85rem;
		color: #5a6570;
	}

	.actions {
		display: flex;
		align-items: center;
		gap: 0.75rem;
		margin-bottom: 1.5rem;
	}

	button {
		font: inherit;
		padding: 0.4rem 1rem;
		border: 1px solid #14181c;
		border-radius: 4px;
		background: #14181c;
		color: #f6f7f9;
		cursor: pointer;
	}

	button.danger {
		border-color: #b3261e;
		background: #b3261e;
	}

	button:disabled {
		cursor: default;
		opacity: 0.6;
	}

	table {
		width: 100%;
		border-collapse: collapse;
		background: #fff;
		border: 1px solid #dde2e6;
		border-radius: 4px;
		margin-bottom: 1.25rem;
	}

	th,
	td {
		padding: 0.5rem 0.7rem;
		text-align: left;
		border-bottom: 1px solid #eceff1;
		vertical-align: top;
	}

	th {
		font-size: 0.85rem;
		text-transform: uppercase;
		letter-spacing: 0.04em;
		color: #5a6570;
	}

	tbody tr:last-child td {
		border-bottom: none;
	}

	.rowactions {
		display: flex;
		gap: 0.4rem;
	}

	.rowactions button {
		padding: 0.2rem 0.6rem;
		font-size: 0.9rem;
	}

	form {
		display: flex;
		flex-direction: column;
		gap: 0.75rem;
		max-width: 44rem;
	}

	form label {
		display: flex;
		flex-direction: column;
		gap: 0.3rem;
		font-weight: 600;
	}

	input,
	textarea {
		font: inherit;
		font-weight: 400;
		padding: 0.45rem 0.6rem;
		border: 1px solid #b8c0c8;
		border-radius: 4px;
		background: #fff;
	}

	textarea {
		resize: vertical;
	}

	.note,
	.empty {
		margin: 0 0 0.75rem;
		font-size: 0.9rem;
		color: #4a5560;
	}

	.card {
		margin: 0 0 1.5rem;
		padding: 0.9rem 1.1rem;
		border: 1px solid #dde2e6;
		border-radius: 4px;
		background: #fff;
	}

	.card h2 {
		margin-top: 0;
	}

	.card .actions {
		margin-bottom: 0.75rem;
	}

	.card table {
		margin-bottom: 0;
	}

	fieldset {
		display: flex;
		flex-wrap: wrap;
		gap: 0.25rem 1.25rem;
		margin: 0 0 0.9rem;
		padding: 0.5rem 0.8rem 0.7rem;
		border: 1px solid #dde2e6;
		border-radius: 4px;
	}

	legend {
		font-size: 0.85rem;
		text-transform: uppercase;
		letter-spacing: 0.04em;
		color: #5a6570;
	}

	label.radio {
		display: flex;
		flex-direction: row;
		align-items: center;
		gap: 0.4rem;
		font-weight: 400;
	}

	.err {
		color: #7f1d1a;
	}

	.error {
		margin: 0 0 0.75rem;
		padding: 0.6rem 0.8rem;
		border: 1px solid #b3261e;
		border-radius: 4px;
		background: #fdecea;
		color: #7f1d1a;
	}
</style>
