<script lang="ts">
	import { invalidate } from '$app/navigation';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();
	let refreshing = $state(false);
	let refreshError = $state('');
	const formatUptime = new Intl.NumberFormat(undefined, {
		style: 'percent',
		maximumFractionDigits: 1,
	});

	async function refresh() {
		refreshing = true;
		refreshError = '';
		try {
			await invalidate('sidecar:gateway');
		} catch (err) {
			refreshError =
				err instanceof Error
					? err.message
					: 'Could not refresh gateway status.';
		} finally {
			refreshing = false;
		}
	}
</script>

<svelte:head>
	<title>Push gateway | Sidecar Admin</title>
</svelte:head>

<div class="heading">
	<h1>Push gateway</h1>
	<button type="button" onclick={refresh} disabled={refreshing}>
		{refreshing ? 'Refreshing…' : 'Refresh'}
	</button>
</div>
{#if refreshError}
	<p role="alert">{refreshError}</p>
{/if}

{#if data.gateway}
	{@const gateway = data.gateway}
	<section class="probe" aria-label="Gateway health">
		<p
			class="state"
			class:up={gateway.up === true}
			class:down={gateway.up === false}
		>
			{gateway.up === true
				? 'Available'
				: gateway.up === false
					? 'Unavailable'
					: 'Status unknown'}
		</p>
		<dl>
			<div>
				<dt>Last check</dt>
				<dd>
					{#if gateway.checked_at}
						<time datetime={gateway.checked_at}>{gateway.checked_at}</time>
					{:else}
						No checks recorded
					{/if}
				</dd>
			</div>
			<div>
				<dt>24-hour uptime</dt>
				<dd>
					{gateway.uptime_24h === null
						? 'Unknown'
						: formatUptime.format(gateway.uptime_24h)}
				</dd>
			</div>
			<div>
				<dt>Busy workers</dt>
				<dd>{gateway.busy_workers ?? 'Unknown'}</dd>
			</div>
			<div>
				<dt>Queue usage</dt>
				<dd>{gateway.queue_usage ?? 'Unknown'}</dd>
			</div>
		</dl>
	</section>

	{#if gateway.totals}
		<table>
			<caption>Gateway delivery totals</caption>
			<thead>
				<tr
					><th scope="col">Platform</th><th scope="col">Success</th><th
						scope="col">Errors</th
					></tr
				>
			</thead>
			<tbody>
				<tr
					><th scope="row">iOS</th><td>{gateway.totals.ios_success}</td><td
						>{gateway.totals.ios_error}</td
					></tr
				>
				<tr
					><th scope="row">Android</th><td>{gateway.totals.android_success}</td
					><td>{gateway.totals.android_error}</td></tr
				>
			</tbody>
		</table>
	{/if}
{:else}
	<p>Push gateway monitoring is unavailable on this deployment.</p>
{/if}

<style>
	.heading {
		display: flex;
		justify-content: space-between;
		align-items: center;
		gap: 1rem;
	}

	button {
		font: inherit;
		padding: 0.35rem 0.75rem;
		border: 1px solid #6c757d;
		border-radius: 4px;
		background: white;
		color: inherit;
		cursor: pointer;
	}

	button:disabled {
		cursor: wait;
		opacity: 0.7;
	}

	.probe {
		border: 1px solid #d6dce2;
		border-radius: 4px;
		background: white;
		padding: 1rem;
	}

	.state {
		display: inline-block;
		margin: 0;
		padding: 0.25rem 0.5rem;
		border-radius: 4px;
		background: #e9edf1;
		font-weight: 600;
	}

	.state.up {
		background: #d7f2df;
		color: #19512a;
	}

	.state.down {
		background: #fae1df;
		color: #82251e;
	}

	dl {
		display: grid;
		grid-template-columns: repeat(auto-fit, minmax(11rem, 1fr));
		gap: 1rem;
		margin: 1rem 0 0;
	}

	dt {
		color: #454f59;
	}

	dd {
		margin: 0.25rem 0 0;
	}

	table {
		width: 100%;
		margin-top: 1.5rem;
		border-collapse: collapse;
		background: white;
	}

	caption {
		text-align: left;
		font-weight: 600;
		margin-bottom: 0.5rem;
	}

	th,
	td {
		border: 1px solid #d6dce2;
		padding: 0.5rem 0.75rem;
		text-align: left;
	}

	[role='alert'] {
		color: #82251e;
	}
</style>
