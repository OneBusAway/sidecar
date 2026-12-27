import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

// The 401 path calls goto, which throws outside a browser build.
// The stub lets these tests take that path and check the redirect.
const { gotoMock } = vi.hoisted(() => ({ gotoMock: vi.fn() }));
vi.mock('$app/navigation', () => ({ goto: gotoMock }));

// vi.mock is hoisted above these imports by Vitest, so ./api sees the stub.
import { api, ApiError, regionPath, whoami } from './api';

const fetchMock = vi.fn<typeof fetch>();

function jsonResponse(status: number, body: unknown): Response {
	return new Response(JSON.stringify(body), {
		status,
		headers: { 'Content-Type': 'application/json' },
	});
}

/** The RequestInit the code under test handed to fetch on its Nth call. */
function initOf(call = 0): RequestInit {
	const args = fetchMock.mock.calls[call];
	expect(args, `fetch call ${call}`).toBeDefined();
	return args[1] ?? {};
}

beforeEach(() => {
	gotoMock.mockReset();
	fetchMock.mockReset();
	vi.stubGlobal('fetch', fetchMock);
	vi.stubGlobal('location', { pathname: '/admin', search: '' });
});

afterEach(() => {
	vi.unstubAllGlobals();
});

describe('request', () => {
	it('posts JSON to the versioned admin path and returns the parsed body', async () => {
		fetchMock.mockResolvedValue(jsonResponse(201, { id: 7 }));

		const created = await api.post<{ id: number }>('/alerts', {
			header: 'Bridge out',
		});

		expect(created).toEqual({ id: 7 });
		expect(fetchMock.mock.calls[0][0]).toBe('/api/admin/v1/alerts');
		const init = initOf();
		expect(init.method).toBe('POST');
		expect(init.headers).toEqual({ 'Content-Type': 'application/json' });
		expect(init.body).toBe('{"header":"Bridge out"}');
	});

	it('sends no body and no Content-Type on a bodyless request', async () => {
		fetchMock.mockResolvedValue(jsonResponse(200, []));

		await api.get('/alerts');

		const init = initOf();
		expect(init.method).toBe('GET');
		expect(init.body).toBeUndefined();
		expect(init.headers).toBeUndefined();
		// The API is same-origin and its cross-site guard depends on staying
		// that way. Naming these keeps the "nothing here is CORS" comment in
		// api.ts honest: setting either would otherwise pass every test.
		expect(init.mode).toBeUndefined();
		expect(init.credentials).toBeUndefined();
	});

	it('returns the parsed response and pagination header together', async () => {
		const response = jsonResponse(200, [{ id: 12 }]);
		response.headers.set('X-Sidecar-Next-Cursor', 'next-page');
		fetchMock.mockResolvedValue(response);

		const page = await api.getWithHeaders<{ id: number }[]>(
			'/regions/0/ghost-bus',
		);
		expect(page.data).toEqual([{ id: 12 }]);
		expect(page.headers.get('X-Sidecar-Next-Cursor')).toBe('next-page');
	});

	it('uses the method matching the helper', async () => {
		// A fresh Response per call: a Response body can only be read once.
		fetchMock.mockImplementation(() => Promise.resolve(jsonResponse(200, {})));
		await api.patch('/alerts/1', {});
		await api.put('/alerts/1/translations/es', {});
		expect(initOf(0).method).toBe('PATCH');
		expect(initOf(1).method).toBe('PUT');
	});

	it('resolves to undefined on 204 rather than choking on an empty body', async () => {
		fetchMock.mockResolvedValue(new Response(null, { status: 204 }));

		await expect(api.del('/alerts/1')).resolves.toBeUndefined();
	});

	it("surfaces the server's error message", async () => {
		fetchMock.mockResolvedValue(
			jsonResponse(400, {
				error: 'start_time must include a UTC offset (region timezone: UTC)',
			}),
		);

		await expect(api.post('/alerts', {})).rejects.toMatchObject({
			status: 400,
			message: 'start_time must include a UTC offset (region timezone: UTC)',
		});
	});

	it('falls back to the status line when the error body is not JSON', async () => {
		fetchMock.mockResolvedValue(
			new Response('<html>gateway</html>', {
				status: 502,
				statusText: 'Bad Gateway',
			}),
		);

		const err = await api.get('/alerts').catch((e: unknown) => e);
		expect(err).toBeInstanceOf(ApiError);
		expect(err).toMatchObject({ status: 502, message: '502 Bad Gateway' });
	});
});

describe('401 handling', () => {
	it('redirects to login with a way back when the session expires mid-session', async () => {
		vi.stubGlobal('location', {
			pathname: '/admin/alerts/7',
			search: '?tab=translations',
		});
		fetchMock.mockResolvedValue(
			jsonResponse(401, { error: 'authentication required' }),
		);

		await expect(api.get('/alerts/7')).rejects.toBeInstanceOf(ApiError);

		expect(gotoMock).toHaveBeenCalledTimes(1);
		expect(gotoMock).toHaveBeenCalledWith(
			'/admin/login?redirectTo=%2Fadmin%2Falerts%2F7%3Ftab%3Dtranslations',
		);
	});

	it('does not redirect when the 401 comes from the session endpoint itself', async () => {
		vi.stubGlobal('location', { pathname: '/admin/login', search: '' });
		fetchMock.mockResolvedValue(
			jsonResponse(401, { error: 'invalid credentials' }),
		);

		await expect(
			api.post('/session', { username: 'a', password: 'b' }),
		).rejects.toMatchObject({
			status: 401,
			message: 'invalid credentials',
		});

		expect(gotoMock).not.toHaveBeenCalled();
	});
});

describe('regionPath', () => {
	it('builds a region-scoped path', () => {
		expect(regionPath(1, '/alerts')).toBe('/regions/1/alerts');
	});

	// Region 0 is Tampa Bay: a template that tests the id for truthiness
	// would emit '/regions//alerts'.
	it('handles region 0', () => {
		expect(regionPath(0, '/alerts/7')).toBe('/regions/0/alerts/7');
	});

	it('accepts the string form route params arrive as', () => {
		expect(regionPath('2', '')).toBe('/regions/2');
	});
});

describe('whoami', () => {
	it('returns the signed-in operator', async () => {
		fetchMock.mockResolvedValue(jsonResponse(200, { username: 'admin' }));

		await expect(whoami()).resolves.toEqual({ username: 'admin' });
		expect(fetchMock.mock.calls[0][0]).toBe('/api/admin/v1/session');
	});

	it('returns null on 401 without bouncing the caller anywhere', async () => {
		fetchMock.mockResolvedValue(
			jsonResponse(401, { error: 'authentication required' }),
		);

		await expect(whoami()).resolves.toBeNull();
		expect(gotoMock).not.toHaveBeenCalled();
	});

	it('rethrows a server failure instead of reporting it as signed out', async () => {
		fetchMock.mockResolvedValue(jsonResponse(500, { error: 'internal error' }));

		await expect(whoami()).rejects.toMatchObject({
			status: 500,
			message: 'internal error',
		});
	});
});
