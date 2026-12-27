// Timezone-explicit datetime mapping between <input type="datetime-local">
// values and the API's RFC 3339-with-offset contract. The API rejects naive
// datetimes, so every submit path MUST go through localInputToRFC3339.

/**
 * offsetMinutes returns the UTC offset, in minutes, that `timeZone` was on at
 * `instant`. Whole-minute granularity is load-bearing: Asia/Kathmandu is
 * +05:45, so rounding to hours would silently move times by 15 minutes.
 */
export function offsetMinutes(instant: Date, timeZone: string): number {
	const dtf = new Intl.DateTimeFormat('en-US', {
		timeZone,
		year: 'numeric',
		month: '2-digit',
		day: '2-digit',
		hour: '2-digit',
		minute: '2-digit',
		second: '2-digit',
		hour12: false,
	});
	const p = Object.fromEntries(
		dtf.formatToParts(instant).map((x) => [x.type, x.value]),
	);
	const asUTC = Date.UTC(
		+p.year,
		+p.month - 1,
		+p.day,
		+p.hour % 24,
		+p.minute,
		+p.second,
	);
	return Math.round((asUTC - instant.getTime()) / 60_000);
}

function localInputParts(input: string) {
	const [date, time = ''] = input.trim().split('T');
	const [year, month, day] = date.split('-').map(Number);
	const parts = /^(\d{1,2}):(\d{2})(?::(\d{2})(?:\.\d+)?)?/.exec(time);
	const hour = Number(parts?.[1] ?? 0);
	const minute = Number(parts?.[2] ?? 0);
	const second = Number(parts?.[3] ?? 0);
	const pad = (value: number) => String(value).padStart(2, '0');
	return {
		date,
		clock: `${pad(hour)}:${pad(minute)}:${pad(second)}`,
		wallTime: Date.UTC(year, month - 1, day, hour, minute, second),
	};
}

function offsetsAtWallTime(wallTime: number, timeZone: string): number[] {
	if (!Number.isFinite(wallTime)) return [];
	// Look on both sides of a clock change. An offset is usable only if its
	// candidate instant has that same offset in the region.
	const day = 24 * 60 * 60 * 1000;
	const candidates = new Set(
		[wallTime - day, wallTime, wallTime + day].map((instant) =>
			offsetMinutes(new Date(instant), timeZone),
		),
	);
	return [...candidates]
		.filter(
			(offset) =>
				offsetMinutes(new Date(wallTime - offset * 60_000), timeZone) ===
				offset,
		)
		.sort((a, b) => b - a);
}

/** List the offsets for the local time, in occurrence order. */
export function localInputOffsets(input: string, timeZone: string): number[] {
	if (!input.trim()) return [];
	return offsetsAtWallTime(localInputParts(input).wallTime, timeZone);
}

export function formatOffset(offset: number): string {
	const sign = offset < 0 ? '-' : '+';
	const abs = Math.abs(offset);
	const hours = String(Math.floor(abs / 60)).padStart(2, '0');
	const minutes = String(abs % 60).padStart(2, '0');
	return `${sign}${hours}:${minutes}`;
}

/** Convert a local picker value using its selected occurrence in the region. */
export function localInputToRFC3339(
	input: string,
	timeZone: string,
	selectedOffset?: number,
): string {
	const { date, clock, wallTime } = localInputParts(input);
	const offsets = offsetsAtWallTime(wallTime, timeZone);
	if (offsets.length === 0) {
		throw new Error(
			`The local time ${input.trim()} does not exist in ${timeZone}. Choose a time before or after the clock change.`,
		);
	}
	const offset =
		selectedOffset !== undefined && offsets.includes(selectedOffset)
			? selectedOffset
			: offsets[0];
	return `${date}T${clock}${formatOffset(offset)}`;
}

/**
 * instantToLocalInput renders an RFC 3339 instant as a naive
 * `<input type="datetime-local">` value in `timeZone` -- the REGION's zone,
 * never the browser's. An operator in Seattle editing a Tampa alert must see
 * Tampa's wall clock.
 */
export function instantToLocalInput(iso: string, timeZone: string): string {
	const instant = new Date(iso);
	const dtf = new Intl.DateTimeFormat('en-CA', {
		timeZone,
		year: 'numeric',
		month: '2-digit',
		day: '2-digit',
		hour: '2-digit',
		minute: '2-digit',
		hour12: false,
	});
	const p = Object.fromEntries(
		dtf.formatToParts(instant).map((x) => [x.type, x.value]),
	);
	return `${p.year}-${p.month}-${p.day}T${p.hour === '24' ? '00' : p.hour}:${p.minute}`;
}
