<script lang="ts">
	import { resolve } from '$app/paths';
	import { formatInstantForRegion } from '$lib/alerts';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();
	const regionParam = $derived(String(data.region.id));
	const hasFilters = $derived(data.query !== '');

	const kindNames: Record<string, string> = {
		alert: 'Service alert',
		alarm: 'Departure alarm',
		live_activity_update: 'Live Activity update',
		live_activity_end: 'Live Activity end',
	};
	const platformNames: Record<string, string> = {
		ios: 'iOS',
		android: 'Android',
		unknown: 'Unknown',
	};
	const statusNames: Record<string, string> = {
		submitted: 'Submitted',
		failed: 'Failed',
		errored: 'Gateway error',
	};

	function pagePath(offset: number) {
		const base = `/regions/${regionParam}/push-deliveries` as const;
		const query = new URLSearchParams(data.query);
		if (offset > 0) query.set('offset', String(offset));
		return query.size ? (`${base}?${query}` as const) : base;
	}
</script>

<svelte:head>
	<title>Push deliveries | Sidecar Admin</title>
</svelte:head>

<a href={resolve('/regions/[region]/alerts', { region: regionParam })}
	>Back to alerts</a
>
<div class="heading">
	<h1>{data.region.name} push deliveries</h1>
	{#if data.csvURL}
		<a href={data.csvURL} rel="external" download>Download CSV</a>
	{/if}
</div>

{#if data.available}
	<form
		action={resolve('/regions/[region]/push-deliveries', {
			region: regionParam,
		})}
		method="get"
		aria-label="Filter push deliveries"
	>
		<label>
			Search deliveries
			<input type="search" name="q" value={data.filters.q} />
		</label>
		<label>
			Status
			<select name="status" value={data.filters.status}>
				<option value="">Any status</option>
				<option value="undelivered">Undelivered</option>
				<option value="submitted">Submitted</option>
				<option value="failed">Failed</option>
				<option value="errored">Gateway error</option>
			</select>
		</label>
		<label>
			Platform
			<select name="platform" value={data.filters.platform}>
				<option value="">Any platform</option>
				<option value="ios">iOS</option>
				<option value="android">Android</option>
				<option value="unknown">Unknown</option>
			</select>
		</label>
		<label>
			Notification
			<select name="kind" value={data.filters.kind}>
				<option value="">Any notification</option>
				{#each Object.entries(kindNames) as [kind, label] (kind)}
					<option value={kind}>{label}</option>
				{/each}
			</select>
		</label>
		<label>
			APNs environment
			<select name="apns_environment" value={data.filters.apns_environment}>
				<option value="">Any environment</option>
				<option value="production">Production</option>
				<option value="sandbox">Sandbox</option>
			</select>
		</label>
		<button type="submit">Apply filters</button>
		{#if hasFilters}
			<a
				href={resolve('/regions/[region]/push-deliveries', {
					region: regionParam,
				})}>Clear filters</a
			>
		{/if}
	</form>

	{#if data.rows.length}
		<div class="table-scroll">
			<table aria-label="Push deliveries">
				<thead>
					<tr>
						<th scope="col">Created ({data.region.timezone || 'UTC'})</th>
						<th scope="col">Notification</th>
						<th scope="col">Platform</th>
						<th scope="col">APNs environment</th>
						<th scope="col">Status</th>
						<th scope="col">Reason</th>
						<th scope="col">Token suffix</th>
					</tr>
				</thead>
				<tbody>
					{#each data.rows as row (row.id)}
						<tr>
							<td
								><time datetime={row.created_at}
									>{formatInstantForRegion(
										row.created_at,
										data.region.timezone,
									)}</time
								></td
							>
							<td>{kindNames[row.kind] ?? row.kind}</td>
							<td>{platformNames[row.platform] ?? row.platform}</td>
							<td>{row.apns_environment || '—'}</td>
							<td>{statusNames[row.status] ?? row.status}</td>
							<td>{row.error_message || '—'}</td>
							<td>{row.token_suffix || '—'}</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{:else}
		<p>
			{hasFilters
				? 'No push deliveries match the filters.'
				: 'No push deliveries recorded.'}
		</p>
	{/if}

	{#if data.offset > 0 || data.hasNext}
		<nav aria-label="Push delivery pages">
			{#if data.offset > 0}
				<a href={resolve(pagePath(Math.max(0, data.offset - data.pageSize)))}
					>Previous page</a
				>
			{/if}
			{#if data.hasNext}
				<a href={resolve(pagePath(data.offset + data.pageSize))}>Next page</a>
			{/if}
		</nav>
	{/if}
{:else}
	<p>Push delivery reporting is unavailable for this region.</p>
{/if}

<style>
	.heading,
	form,
	nav {
		display: flex;
		flex-wrap: wrap;
		align-items: center;
		gap: 1rem;
	}

	.heading {
		justify-content: space-between;
	}

	form {
		align-items: end;
		padding: 1rem 0;
	}

	label {
		display: grid;
		gap: 0.25rem;
	}

	input,
	select,
	button {
		font: inherit;
		padding: 0.4rem 0.5rem;
	}

	.table-scroll {
		max-width: 100%;
		overflow-x: auto;
	}

	table {
		width: 100%;
		border-collapse: collapse;
		background: white;
	}

	th,
	td {
		border: 1px solid #d6dce2;
		padding: 0.5rem 0.75rem;
		text-align: left;
	}

	nav {
		margin-top: 1rem;
	}
</style>
