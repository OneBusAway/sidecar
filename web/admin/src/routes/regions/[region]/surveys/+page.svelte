<script lang="ts">
	import { resolve } from '$app/paths';
	import { formatInstantForRegion } from '$lib/alerts';
	import { regionPath } from '$lib/api';
	import type { PageProps } from './$types';

	let { data }: PageProps = $props();

	let studyID = $state('');
	const regionParam = $derived(String(data.region.id));
	const studyNames = $derived(
		new Map(data.studies.map((study) => [study.id, study.name])),
	);
	const surveys = $derived(
		studyID === ''
			? data.surveys
			: data.surveys.filter((survey) => String(survey.study_id) === studyID),
	);

	function formatDate(date: string | null): string {
		return date ? formatInstantForRegion(date, data.region.timezone) : '—';
	}

	function responsesURL(surveyID: number): string {
		return (
			'/api/admin/v1' +
			regionPath(regionParam, `/surveys/${surveyID}/responses.csv`)
		);
	}
</script>

<a href={resolve('/regions/[region]/alerts', { region: regionParam })}
	>Back to alerts</a
>
<h1>{data.region.name} surveys</h1>

{#if !data.available}
	<p>Surveys are unavailable in this deployment.</p>
{:else if data.surveys.length === 0}
	<p>No surveys have been created for this region.</p>
{:else}
	<label class="study">
		Study
		<select bind:value={studyID}>
			<option value="">All studies</option>
			{#each data.studies as study (study.id)}
				<option value={String(study.id)}>{study.name}</option>
			{/each}
		</select>
	</label>
	{#if data.region.timezone}
		<p class="zone">Schedule times use {data.region.timezone}.</p>
	{/if}
	{#if surveys.length === 0}
		<p role="status">No surveys in this study.</p>
	{:else}
		<div class="table-wrap">
			<table aria-label="Surveys">
				<thead>
					<tr>
						<th scope="col">Survey</th>
						<th scope="col">Study</th>
						<th scope="col">Availability</th>
						<th scope="col">Start</th>
						<th scope="col">End</th>
						<th scope="col">Responses</th>
						<th scope="col">Export</th>
					</tr>
				</thead>
				<tbody>
					{#each surveys as survey (survey.id)}
						<tr>
							<th scope="row">{survey.name}</th>
							<td
								>{studyNames.get(survey.study_id) ??
									`Study ${survey.study_id}`}</td
							>
							<td>{survey.available ? 'Available' : 'Unavailable'}</td>
							<td>{formatDate(survey.start_date)}</td>
							<td>{formatDate(survey.end_date)}</td>
							<td>{survey.response_count}</td>
							<td>
								<a
									href={responsesURL(survey.id)}
									aria-label={`Download responses for ${survey.name}`}
									rel="external"
									download
								>
									CSV
								</a>
							</td>
						</tr>
					{/each}
				</tbody>
			</table>
		</div>
	{/if}
{/if}

<style>
	.study {
		display: grid;
		gap: 0.25rem;
		max-width: 25rem;
		margin-bottom: 1rem;
	}

	.zone {
		color: #4a5560;
		font-size: 0.9rem;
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
</style>
