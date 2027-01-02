/**
 * Focused regressions for the Memory acceptance runner's pure provider
 * selection, model/row validation, log redaction, and Playwright
 * environment boundary. Importing run.ts must not start main().
 */

import { mkdtemp, rm, writeFile } from 'node:fs/promises'
import {
	createServer,
	type IncomingMessage,
	type ServerResponse
} from 'node:http'
import type { AddressInfo } from 'node:net'
import { tmpdir } from 'node:os'
import { join } from 'node:path'

import { afterEach, describe, expect, it } from 'vitest'

import {
	authedJSON,
	type DevSeeds,
	findProviderRow,
	type PlaywrightJourney,
	type PlaywrightRun,
	pickDevModel,
	pickDevProvider,
	playwrightEnv,
	sanitizedLogTail
} from '../e2e/memory/run'

let tempDir = ''
const serverClosers: Array<() => Promise<void>> = []

afterEach(async () => {
	let close = serverClosers.pop()
	while (close) {
		await close()
		close = serverClosers.pop()
	}
	if (tempDir) {
		await rm(tempDir, { recursive: true, force: true })
		tempDir = ''
	}
})

async function loopbackServer(
	handler: (req: IncomingMessage, res: ServerResponse) => void
): Promise<string> {
	const server = createServer(handler)
	const listening = Promise.withResolvers<void>()
	server.listen(0, '127.0.0.1', listening.resolve)
	await listening.promise
	const address = server.address() as AddressInfo
	serverClosers.push(() => {
		const closed = Promise.withResolvers<void>()
		server.closeAllConnections()
		server.close((error) => {
			if (error) closed.reject(error)
			else closed.resolve()
		})
		return closed.promise
	})
	return `http://127.0.0.1:${address.port}`
}

describe('pickDevProvider', () => {
	it('reaches both seeded providers without a fixed preference', () => {
		expect(pickDevProvider(() => 0)).toMatchObject({
			pair: 'openai',
			name: 'Dev (OpenAI)'
		})
		expect(pickDevProvider(() => 0.999)).toMatchObject({
			pair: 'anthropic',
			name: 'Dev (Anthropic)'
		})
	})
})

describe('pickDevModel', () => {
	const anthropic = pickDevProvider(() => 0.999)

	it('uses a listed explicit override', () => {
		expect(pickDevModel(anthropic, 'claude-2', ['claude-1', 'claude-2'])).toBe(
			'claude-2'
		)
	})

	it('falls back to the first listed model when the override is empty', () => {
		expect(pickDevModel(anthropic, '', ['claude-1', 'claude-2'])).toBe(
			'claude-1'
		)
	})

	it('rejects an unlisted override with the provider-specific variable and name', () => {
		expect(() => pickDevModel(anthropic, 'claude-9', ['claude-1'])).toThrow(
			'AVA_DEV_ANTHROPIC_MODEL=claude-9 is not listed by "Dev (Anthropic)"'
		)
	})

	it('rejects an empty listing', () => {
		expect(() => pickDevModel(anthropic, '', [])).toThrow(
			'"Dev (Anthropic)" lists no models'
		)
	})
})

describe('findProviderRow', () => {
	const provider = pickDevProvider(() => 0)
	const rows = [
		{
			id: 'p1',
			name: 'Dev (OpenAI)',
			baseUrl: 'https://o.test/v1',
			protocol: 'openai-responses'
		},
		{
			id: 'p2',
			name: 'Dev (Anthropic)',
			baseUrl: 'https://a.test',
			protocol: 'anthropic'
		}
	]

	it('returns the named seeded row', () => {
		expect(findProviderRow(rows, provider)).toEqual(rows[0])
	})

	it('rejects a missing provider row', () => {
		expect(() => findProviderRow([rows[1]], provider)).toThrow(
			'"Dev (OpenAI)" was not seeded by the dev boot'
		)
	})

	it('rejects a protocol mismatch', () => {
		expect(() =>
			findProviderRow([{ ...rows[0], protocol: 'anthropic' }], provider)
		).toThrow(
			'"Dev (OpenAI)" seeded with protocol anthropic, want openai-responses'
		)
	})
})

describe('sanitizedLogTail', () => {
	it('redacts both provider keys and runner credentials', async () => {
		tempDir = await mkdtemp(join(tmpdir(), 'ava-mem-acc-runner-'))
		const logFile = join(tempDir, 'ava.log')
		const creds = {
			masterKey: 'master-key-1',
			uiToken: 'ui-token-1',
			tenantKey: 'tenant-key-1',
			controlToken: 'control-token-1'
		}
		const seeds: DevSeeds = {
			openai: {
				baseUrl: 'https://o.test/v1',
				apiKey: 'openai-key-1',
				model: ''
			},
			anthropic: {
				baseUrl: 'https://a.test',
				apiKey: 'anthropic-key-1',
				model: ''
			}
		}
		await writeFile(
			logFile,
			[
				'master-key-1',
				'ui-token-1',
				'tenant-key-1',
				'control-token-1',
				'openai-key-1',
				'anthropic-key-1',
				'keep-me'
			].join(' ')
		)

		const out = sanitizedLogTail(logFile, creds, seeds)

		expect(out).toContain('keep-me')
		expect(out).toContain('[redacted]')
		for (const secret of [
			...Object.values(creds),
			seeds.openai.apiKey,
			seeds.anthropic.apiKey
		]) {
			expect(out).not.toContain(secret)
		}
	})
})

describe('authedJSON', () => {
	// Short enough to keep the stall tests quick; only the timeout tests pass it.
	const TIMEOUT_MS = 100
	// Generous so normal loopback traffic cannot trip the deadline under load.
	const SANITY_TIMEOUT_MS = 5_000

	it('forwards the exchange cookie and returns parsed JSON', async () => {
		let cookieHeader: string | undefined
		const origin = await loopbackServer((req, res) => {
			if (req.url === '/api/auth/exchange' && req.method === 'POST') {
				res.writeHead(200, {
					'content-type': 'application/json',
					'set-cookie': 'sid=session-1; Path=/; HttpOnly'
				})
				res.end('{}')
				return
			}
			if (req.url === '/api/providers' && req.method === 'GET') {
				cookieHeader = req.headers.cookie
				res.writeHead(200, { 'content-type': 'application/json' })
				res.end(JSON.stringify({ providers: [{ id: 'p1' }] }))
				return
			}
			res.writeHead(404)
			res.end()
		})

		const body = await authedJSON<{ providers: Array<{ id: string }> }>(
			origin,
			'ui-token',
			'/api/providers',
			SANITY_TIMEOUT_MS
		)

		expect(cookieHeader).toBe('sid=session-1')
		expect(body).toEqual({ providers: [{ id: 'p1' }] })
	})

	it('times out when the auth exchange never responds', async () => {
		const origin = await loopbackServer(() => {})
		await expect(
			authedJSON(origin, 'ui-token', '/api/providers', TIMEOUT_MS)
		).rejects.toThrow(`POST /api/auth/exchange timed out after ${TIMEOUT_MS}ms`)
	})

	it('times out when GET headers never arrive', async () => {
		const origin = await loopbackServer((req, res) => {
			if (req.url === '/api/auth/exchange') {
				res.writeHead(200, {
					'content-type': 'application/json',
					'set-cookie': 'sid=session-1; Path=/'
				})
				res.end('{}')
				return
			}
			// Never write headers for the GET request.
		})
		await expect(
			authedJSON(origin, 'ui-token', '/api/providers', TIMEOUT_MS)
		).rejects.toThrow(`GET /api/providers timed out after ${TIMEOUT_MS}ms`)
	})

	it('times out when the GET body stalls after headers', async () => {
		const origin = await loopbackServer((req, res) => {
			if (req.url === '/api/auth/exchange') {
				res.writeHead(200, {
					'content-type': 'application/json',
					'set-cookie': 'sid=session-1; Path=/'
				})
				res.end('{}')
				return
			}
			res.writeHead(200, { 'content-type': 'application/json' })
			res.write('{"providers":[')
		})
		await expect(
			authedJSON(origin, 'ui-token', '/api/providers', TIMEOUT_MS)
		).rejects.toThrow(`GET /api/providers timed out after ${TIMEOUT_MS}ms`)
	})

	it('preserves non-2xx failures instead of reporting a timeout', async () => {
		const exchangeOrigin = await loopbackServer((_req, res) => {
			res.writeHead(401)
			res.end()
		})
		await expect(
			authedJSON(
				exchangeOrigin,
				'ui-token',
				'/api/providers',
				SANITY_TIMEOUT_MS
			)
		).rejects.toThrow('auth exchange failed: 401')

		const getOrigin = await loopbackServer((req, res) => {
			if (req.url === '/api/auth/exchange') {
				res.writeHead(200, {
					'content-type': 'application/json',
					'set-cookie': 'sid=session-1; Path=/'
				})
				res.end('{}')
				return
			}
			res.writeHead(500)
			res.end()
		})
		await expect(
			authedJSON(getOrigin, 'ui-token', '/api/providers', SANITY_TIMEOUT_MS)
		).rejects.toThrow('GET /api/providers failed: 500')
	})
})

describe('playwrightEnv', () => {
	it('strips dev and ambient LLM credentials and keeps only explicit runner values', () => {
		const run: PlaywrightRun = {
			uiOrigin: 'http://127.0.0.1:4100',
			controlOrigin: 'http://127.0.0.1:4101',
			controlToken: 'control-token',
			artifacts: '/tmp/pw',
			tenantKey: 'tenant-key',
			uiToken: 'ui-token'
		}
		const journey: PlaywrightJourney = {
			provider: 'Dev (OpenAI)',
			providerId: 'p1',
			model: 'm1'
		}
		const env = playwrightEnv(
			{
				PATH: '/bin',
				KEEP_ME: 'yes',
				UNSET: undefined,
				AVA_DEV_OPENAI_BASE_URL: 'https://o.test/v1',
				AVA_DEV_OPENAI_API_KEY: 'openai-dev-key',
				AVA_DEV_ANTHROPIC_BASE_URL: 'https://a.test',
				AVA_DEV_ANTHROPIC_API_KEY: 'anthropic-dev-key',
				AVA_DEV_OPENAI_MODEL: 'openai-model',
				AVA_DEV_ANTHROPIC_MODEL: 'anthropic-model',
				AVA_OTHER: 'ava-other',
				VITE_X: 'vite-value',
				OPENAI_API_KEY: 'ambient-openai',
				ANTHROPIC_API_KEY: 'ambient-anthropic',
				ANTHROPIC_AUTH_TOKEN: 'ambient-auth',
				HINDSIGHT_API_LLM_API_KEY: 'ambient-hindsight'
			},
			run,
			journey
		)

		expect(env).toMatchObject({
			PATH: '/bin',
			KEEP_ME: 'yes',
			AVA_MEMORY_ACC_UI_ORIGIN: 'http://127.0.0.1:4100',
			AVA_MEMORY_ACC_CONTROL: 'http://127.0.0.1:4101',
			AVA_MEMORY_ACC_CONTROL_TOKEN: 'control-token',
			AVA_MEMORY_ACC_ARTIFACTS: '/tmp/pw',
			AVA_MEMORY_ACC_TENANT_KEY: 'tenant-key',
			AVA_MEMORY_ACC_PROVIDER: 'Dev (OpenAI)',
			AVA_MEMORY_ACC_PROVIDER_ID: 'p1',
			AVA_MEMORY_ACC_MODEL: 'm1',
			AVA_UI_TOKEN: 'ui-token',
			NO_COLOR: '1'
		})
		for (const blocked of [
			'AVA_DEV_OPENAI_BASE_URL',
			'AVA_DEV_OPENAI_API_KEY',
			'AVA_DEV_ANTHROPIC_BASE_URL',
			'AVA_DEV_ANTHROPIC_API_KEY',
			'AVA_DEV_OPENAI_MODEL',
			'AVA_DEV_ANTHROPIC_MODEL',
			'UNSET',
			'AVA_OTHER',
			'VITE_X',
			'OPENAI_API_KEY',
			'ANTHROPIC_API_KEY',
			'ANTHROPIC_AUTH_TOKEN',
			'HINDSIGHT_API_LLM_API_KEY'
		]) {
			expect(env[blocked]).toBeUndefined()
		}
		expect(JSON.stringify(env)).not.toContain('openai-dev-key')
		expect(JSON.stringify(env)).not.toContain('anthropic-dev-key')
	})
})
