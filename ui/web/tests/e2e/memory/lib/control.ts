/**
 * The runner's private, token-authenticated loopback control server.
 * It exists only for the browser journey to request journey-scoped
 * orchestration (backend restart, external fixture lifecycle, vault
 * audits) and non-secret observations. It is not part of ava, adds no
 * production route, and dies with the runner.
 */

import type { IncomingMessage, ServerResponse } from 'node:http'
import { createServer, type Server } from 'node:http'
import type { ControlRequestBody } from './control-types'
import { freePort } from './net'

type ControlHandler = (body: ControlRequestBody) => Promise<unknown> | unknown

const MAX_BODY_BYTES = 4096

export class ControlServer {
	private readonly handlers: Record<string, ControlHandler>
	private readonly token: string
	private server: Server | null = null
	port = 0
	origin = ''

	constructor(handlers: Record<string, ControlHandler>, token: string) {
		this.handlers = handlers
		this.token = token
	}

	async start(): Promise<string> {
		this.port = await freePort()
		const { promise, resolve, reject } = Promise.withResolvers<void>()
		this.server = createServer((req, res) => {
			void this.dispatch(req, res)
		})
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

	private async dispatch(
		req: IncomingMessage,
		res: ServerResponse
	): Promise<void> {
		const url = new URL(req.url ?? '/', 'http://127.0.0.1')
		if (req.method === 'GET' && url.pathname === '/health') {
			res.writeHead(200)
			res.end('ok')
			return
		}
		if (req.method !== 'POST' || url.pathname !== '/op') {
			res.writeHead(404, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: false, error: 'not found' }))
			return
		}
		if (req.headers.authorization !== `Bearer ${this.token}`) {
			res.writeHead(401, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: false, error: 'unauthorized' }))
			return
		}
		const chunks: Buffer[] = []
		let size = 0
		for await (const chunk of req) {
			size += (chunk as Buffer).length
			if (size > MAX_BODY_BYTES) {
				res.writeHead(413, { 'content-type': 'application/json' })
				res.end(JSON.stringify({ ok: false, error: 'body too large' }))
				return
			}
			chunks.push(chunk as Buffer)
		}
		let body: ControlRequestBody
		try {
			body = JSON.parse(
				Buffer.concat(chunks).toString('utf8') || '{}'
			) as ControlRequestBody
		} catch {
			res.writeHead(400, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: false, error: 'invalid JSON body' }))
			return
		}
		const handler = this.handlers[body.op]
		if (!handler || typeof handler !== 'function') {
			res.writeHead(400, { 'content-type': 'application/json' })
			res.end(
				JSON.stringify({ ok: false, error: `unknown op '${String(body.op)}'` })
			)
			return
		}
		try {
			const value = await handler(body)
			res.writeHead(200, { 'content-type': 'application/json' })
			res.end(JSON.stringify({ ok: true, value: value ?? null }))
		} catch (err) {
			res.writeHead(500, { 'content-type': 'application/json' })
			res.end(
				JSON.stringify({
					ok: false,
					error: err instanceof Error ? err.message : 'control op failed'
				})
			)
		}
	}
}
