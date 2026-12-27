<script lang="ts">
	import { formatInstantForRegion } from '$lib/alerts';
	import type { AlertFeedPreview } from '$lib/types';

	let { feed, timezone }: { feed: AlertFeedPreview; timezone: string } =
		$props();

	const alert = $derived(feed.entity[0]?.alert);
	const period = $derived(alert?.activePeriod[0]);

	function formatFeedTime(seconds: string): string {
		return formatInstantForRegion(
			new Date(Number(seconds) * 1000).toISOString(),
			timezone,
		);
	}
</script>

{#if alert && period}
	<details>
		<summary>Preview saved rider feed</summary>
		<dl>
			<dt>Agency</dt>
			<dd>{alert.informedEntity[0]?.agencyId}</dd>
			<dt>Active period ({timezone || 'UTC'})</dt>
			<dd>{formatFeedTime(period.start)} to {formatFeedTime(period.end)}</dd>
			{#each alert.headerText.translation as header (header.language)}
				<dt>Header ({header.language})</dt>
				<dd lang={header.language}>{header.text}</dd>
			{/each}
			{#each alert.descriptionText?.translation ?? [] as description (description.language)}
				<dt>Description ({description.language})</dt>
				<dd lang={description.language}>{description.text}</dd>
			{/each}
		</dl>
	</details>
{/if}

<style>
	details {
		margin: 1rem 0;
	}

	dl {
		display: grid;
		grid-template-columns: minmax(8rem, max-content) minmax(0, 1fr);
		gap: 0.45rem 0.75rem;
	}

	dt {
		font-weight: 600;
	}

	dd {
		margin: 0;
		overflow-wrap: anywhere;
		white-space: pre-wrap;
	}
</style>
