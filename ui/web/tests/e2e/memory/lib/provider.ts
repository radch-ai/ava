/**
 * Test-owned loopback OpenAI-compatible provider fixture.
 *
 * Serves exactly what connection acceptance needs: model discovery on
 * `GET /models` (ava's provider probe and resolver hit this). The
 * locked Hindsight release performs no LLM call at startup (its
 * launcher builds the engine from configuration; embeddings/reranking
 * keep the packaged local defaults), so no chat/embedding/rerank
 * response is implemented. Any such request is a memory or extraction
 * workload and is recorded as a violation — the run fails on it.
 */
import type { ServerResponse } from 'node:http'
import { createServer, type IncomingMessage, type Server } from 'node:http'

import { freePort } from './net'

/** The declared dummy model this fixture advertises. */
export const DUMMY_MODEL_ID = 'ava-acceptance-dummy-model'
/** Provider display name used when seeding through the real API. */
export const DUMMY_PROVIDER_NAME = 'ava-acceptance-dummy'

interface ProviderRequest {
	method: string
	path: string
	authorized: boolean
}

export interface ProviderLog {
	requests: ProviderRequest[]
	/** LLM startup-validation probes the locked release makes on boot. */
	llmValidation: string[]
	/** Memory/extraction workloads beyond that boot probe — each fails the run. */
	violations: string[]
	/** Any other unexpected request path. */
	unexpected: string[]
}

const VALIDATION_PATH = /\/(responses|(chat\/)?completions)$/
const WORKLOAD_PATH = /\/embeddings(\/.*)?$|\/rerank(\/.*)?$/

export class DummyProvider {
	readonly requests: ProviderRequest[] = []
	readonly llmValidation: string[] = []
	readonly violations: string[] = []
	readonly unexpected: string[] = []
	origin = ''
	port = 0

	private readonly apiKey: string
	private server: Server | null = null

	constructor(apiKey: string) {
		this.apiKey = apiKey
	}

	async start(): Promise<string> {
		this.port = await freePort()
		const { promise, resolve, reject } = Promise.withResolvers<void>()
		this.server = createServer((req, res) => this.handle(req, res))
		this.server.once('error', reject)
		this.server.listen(this.port, '127.0.0.1', resolve)
		await promise
		this.origin = `http://127.0.0.1:${this.port}`
		return this.origin
	}

	async stop(): Promise<void> {
		const server = this.server
		if (!server) return
		this.server = null
		const { promise, resolve } = Promise.withResolvers<void>()
		server.close(() => resolve())
		server.closeAllConnections()
		await promise
	}

	log(): ProviderLog {
		return {
			requests: [...this.requests],
			llmValidation: [...this.llmValidation],
			violations: [...this.violations],
			unexpected: [...this.unexpected]
		}
	}

	private handle(req: IncomingMessage, res: ServerResponse): void {
		const url = new URL(req.url ?? '/', 'http://127.0.0.1')
		const path = url.pathname.replace(/\/+$/, '') || '/'
		const authorized = req.headers.authorization === `Bearer ${this.apiKey}`
		this.requests.push({ method: req.method ?? '', path, authorized })
		req.resume()

		if (req.method === 'GET' && (path === '/models' || path === '/v1/models')) {
			if (!authorized) {
				res.writeHead(401, { 'content-type': 'application/json' })
				res.end(JSON.stringify({ error: { message: 'invalid key' } }))
				return
			}
			res.writeHead(200, { 'content-type': 'application/json' })
			res.end(
				JSON.stringify({
					object: 'list',
					data: [{ id: DUMMY_MODEL_ID, object: 'model', context_length: 8192 }]
				})
			)
			return
		}

		if (VALIDATION_PATH.test(path) && req.method === 'POST') {
			// The locked release probes the configured LLM once at
			// startup, and every provider or custom-model save sends one
			// tiny prompt probe; a minimal valid answer fits both. Recorded
			// separately so a later real workload still stands out.
			this.llmValidation.push(`${req.method ?? ''} ${path}`)
			res.writeHead(200, { 'content-type': 'application/json' })
			if (path.endsWith('/responses')) {
				res.end(
					JSON.stringify({
						id: 'resp_acceptance',
						object: 'response',
						created_at: 0,
						model: DUMMY_MODEL_ID,
						status: 'completed',
						output: [],
						usage: { input_tokens: 1, output_tokens: 1, total_tokens: 2 }
					})
				)
				return
			}
			res.end(
				JSON.stringify({
					id: 'chatcmpl-acceptance',
					object: 'chat.completion',
					created: 0,
					model: DUMMY_MODEL_ID,
					choices: [
						{
							index: 0,
							message: { role: 'assistant', content: 'ok' },
							finish_reason: 'stop'
						}
					],
					usage: { prompt_tokens: 1, completion_tokens: 1, total_tokens: 2 }
				})
			)
			return
		}

		if (WORKLOAD_PATH.test(path)) {
			// A memory/extraction workload against the dummy endpoint is
			// an acceptance failure even though it gets a 400: the run
			// must fail on it, not merely observe it.
			this.violations.push(`${req.method ?? ''} ${path}`)
			res.writeHead(400, { 'content-type': 'application/json' })
			res.end(
				JSON.stringify({
					error: {
						message:
							'memory workload requests are not part of connection acceptance'
					}
				})
			)
			return
		}

		this.unexpected.push(`${req.method ?? ''} ${path}`)
		res.writeHead(404, { 'content-type': 'application/json' })
		res.end(JSON.stringify({ error: { message: 'not found' } }))
	}
}
