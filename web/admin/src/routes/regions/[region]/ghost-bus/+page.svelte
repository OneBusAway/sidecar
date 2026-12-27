<script lang="ts">
	import { resolve } from '$app/paths';
	import { formatInstantForRegion } from '$lib/alerts';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();
	const regionParam = $derived(String(data.region.id));

	function pageQuery(cursor = ''): '' | `?${string}` {
		const query = new URLSearchParams();
		if (data.filters.since) query.set('since', data.filters.since);
		if (data.filters.before) query.set('before', data.filters.before);
		if (cursor) query.set('cursor', cursor);
		return query.size ? `?${query}` : '';
	}

	const snapshotLabels: Record<string, string> = {
		captured: 'Captured',
		pending: 'Pending',
		unavailable: 'Unavailable',
	};
</script>

<a href={resolve('/regions/[region]/alerts', { region: regionParam })}
	>Back to alerts</a
>
<div class="heading">
	<h1>{data.region.name} ghost bus reports</h1>
	{#if data.available}<a href={data.csvURL} rel="external" download
			>Download CSV</a
		>{/if}
</div>

{#if data.available}
	<form
		action={resolve('/regions/[region]/ghost-bus', { region: regionParam })}
		method="get"
		aria-label="Filter ghost bus reports"
	>
		<label
			>From (UTC)<input
				name="since"
				type="date"
				value={data.filters.since}
			/></label
		>
		<label
			>Before (UTC)<input
				name="before"
				type="date"
				value={data.filters.before}
			/></label
		>
		<button type="submit">Apply dates</button>
	</form>
	{#if data.reports.length === 0}
		<p>No reports for this period.</p>
	{:else}
		<div class="table-wrap">
			<table aria-label="Ghost bus reports">
				<thead>
					<tr>
						<th scope="col">Reported ({data.region.timezone || 'UTC'})</th>
						<th scope="col">Route ID</th>
						<th scope="col">Trip ID</th>
						<th scope="col">Stop ID</th>
						<th scope="col">Wait (min)</th>
						<th scope="col">Snapshot</th>
					</tr>
				</thead>
				<tbody>
					{#each data.reports as report (report.id)}
						<tr>
							<td
								><time datetime={report.created_at}
									>{formatInstantForRegion(
										report.created_at,
										data.region.timezone,
									)}</time
								></td
							>
							<td>{report.route_identifier || '—'}</td>
							<td>{report.trip_identifier}</td>
							<td>{report.stop_identifier || '—'}</td>
							<td>{report.wait_duration_minutes}</td>
							<td
								>{snapshotLabels[report.snapshot_status] ??
									report.snapshot_status}</td
							>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}
	{#if data.cursor || data.nextCursor}
		<nav aria-label="Report pages">
			{#if data.cursor}<a
					href={resolve(`/regions/${regionParam}/ghost-bus${pageQuery()}`)}
					>First page</a
				>{/if}
			{#if data.nextCursor}<a
					href={resolve(
						`/regions/${regionParam}/ghost-bus${pageQuery(data.nextCursor)}`,
					)}>Next page</a
				>{/if}
		</nav>
	{/if}
{:else}
	<p>Ghost bus reports are unavailable in this deployment.</p>
{/if}

<style>
	.heading,
	form,
	nav {
		display: flex;
		flex-wrap: wrap;
		gap: 1rem;
	}

	.heading {
		align-items: center;
		justify-content: space-between;
	}

	form {
		align-items: flex-end;
		margin-bottom: 1rem;
	}

	form label {
		display: grid;
		gap: 0.25rem;
	}

	.table-wrap {
		overflow-x: auto;
	}

	table {
		width: 100%;
		border-collapse: collapse;
		background: #fff;
		border: 1px solid #dde2e6;
	}

	th,
	td {
		padding: 0.55rem 0.7rem;
		text-align: left;
		border-bottom: 1px solid #eceff1;
		vertical-align: top;
	}

	thead th {
		color: #5a6570;
		font-size: 0.85rem;
	}

	nav {
		margin-top: 1rem;
	}
</style>
