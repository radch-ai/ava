/**
 * tests/e2e/fixtures/oauth-provider.ts
 *
 * A controlled OAuth authorization server (TLS) plus the MCP resource it
 * protects (loopback HTTP), sharing token state in one process so a
 * real-backend browser run can complete a whole sign-in: consent page,
 * real redirects, code + PKCE exchange, Bearer-protected tools.
 *
 * The certificate is loopback-only test material, committed on purpose:
 * the ava process must trust it before this fixture starts, through
 *   SSL_CERT_FILE=$PWD/ui/web/tests/e2e/fixtures/oauth-provider.crt   (repo root)
 * Regenerate it with the command below. The certificate is a leaf, never
 * a CA: the key is public, so while ava trusts it, it must not be able
 * to vouch for any other certificate.
 *   openssl req -x509 -newkey rsa:2048 -nodes -days 3650 \
 *     -keyout oauth-provider.key -out oauth-provider.crt \
 *     -subj "/CN=ava-e2e-oauth" -addext "subjectAltName=IP:127.0.0.1" \
 *     -addext "basicConstraints=critical,CA:FALSE"
 *
 * Authorization server routes:
 *   GET  /.well-known/oauth-authorization-server and
 *        /.well-known/openid-configuration
 *   POST /register            RFC 7591 (off in the advanced-setup mode)
 *   GET  /authorize           the consent page a browser renders
 *   GET  /authorize/decision  Allow/Deny → 302 back to the callback
 *   POST /token               authorization_code + PKCE S256, refresh rotation
 * MCP resource routes:
 *   GET  /.well-known/oauth-protected-resource[/mcp]
 *   POST /mcp                 JSON-RPC, Bearer required
 *
 * Node built-ins only; one JSON-RPC object per POST, like the other
 * e2e fixtures.
 */
import { createHash, randomBytes } from 'node:crypto'
import { readFileSync } from 'node:fs'
import { createServer, type Server } from 'node:http'
import { createServer as createTLSServer } from 'node:https'

export interface OAuthFixture {
	/** http://127.0.0.1:PORT/mcp — the protected MCP endpoint. */
	mcpUrl: string
	/** The Authorization header of the last MCP request. */
	lastAuthorization(): string
	/** Switch the provider between automatic and supplied client setup. */
	setMode(mode: {
		registration?: boolean
		staticClient?: { id: string; secret: string }
	}): void
	close(): Promise<void>
}

interface PendingCode {
	clientId: string
	redirect: string
	challenge: string
}

const hex = (bytes = 16): string => randomBytes(bytes).toString('hex')

const tools = () => [
	{
		name: 'echo',
		description: 'Echo the given text.',
		inputSchema: {
			type: 'object',
			properties: { text: { type: 'string' } },
			required: ['text']
		}
	}
]

function s256(verifier: string): string {
	return createHash('sha256').update(verifier).digest('base64url')
}

export function startOAuthProvider(host = '127.0.0.1'): Promise<OAuthFixture> {
	let providerUrl = ''
	let mcpUrl = ''
	let lastAuth = ''
	let mode: {
		registration: boolean
		staticClient?: { id: string; secret: string }
	} = {
		registration: true
	}
	const codes = new Map<string, PendingCode>()
	const issued = new Set<string>()
	const refreshes = new Map<string, { clientId: string; secret?: string }>()

	const metadata = () => ({
		issuer: providerUrl,
		authorization_endpoint: `${providerUrl}/authorize`,
		token_endpoint: `${providerUrl}/token`,
		...(mode.registration
			? { registration_endpoint: `${providerUrl}/register` }
			: {}),
		response_types_supported: ['code'],
		grant_types_supported: ['authorization_code', 'refresh_token'],
		token_endpoint_auth_methods_supported: [
			'none',
			'client_secret_basic',
			'client_secret_post'
		],
		code_challenge_methods_supported: ['S256'],
		scopes_supported: ['mcp:tools']
	})

	const form = async (req: import('node:http').IncomingMessage) => {
		const chunks: Buffer[] = []
		for await (const chunk of req) chunks.push(chunk as Buffer)
		return new URLSearchParams(Buffer.concat(chunks).toString('utf8'))
	}

	const json = (
		res: import('node:http').ServerResponse,
		status: number,
		body: unknown
	) => {
		res.writeHead(status, { 'Content-Type': 'application/json' })
		res.end(JSON.stringify(body))
	}

	const redirect = (
		res: import('node:http').ServerResponse,
		location: string
	) => {
		res.writeHead(302, { Location: location })
		res.end()
	}

	const as: Server = createTLSServer(
		{
			key: readFileSync(new URL('oauth-provider.key', import.meta.url)),
			cert: readFileSync(new URL('oauth-provider.crt', import.meta.url))
		},
		(req, res) => {
			const url = new URL(req.url ?? '/', 'https://127.0.0.1')
			if (
				req.method === 'GET' &&
				(url.pathname === '/.well-known/oauth-authorization-server' ||
					url.pathname === '/.well-known/openid-configuration')
			) {
				json(res, 200, metadata())
				return
			}
			if (req.method === 'POST' && url.pathname === '/register') {
				if (!mode.registration) {
					json(res, 404, { error: 'not_found' })
					return
				}
				json(res, 201, {
					client_id: `e2e-${hex(6)}`,
					token_endpoint_auth_method: 'none'
				})
				return
			}
			if (req.method === 'GET' && url.pathname === '/authorize') {
				const clientId = url.searchParams.get('client_id') ?? ''
				if (
					url.searchParams.get('response_type') !== 'code' ||
					!url.searchParams.get('redirect_uri') ||
					!url.searchParams.get('state') ||
					url.searchParams.get('code_challenge_method') !== 'S256' ||
					!url.searchParams.get('code_challenge') ||
					(mode.staticClient
						? clientId !== mode.staticClient.id
						: clientId === '')
				) {
					json(res, 400, { error: 'invalid_request' })
					return
				}
				const decision = new URLSearchParams(url.search)
				res.writeHead(200, { 'Content-Type': 'text/html; charset=utf-8' })
				res.end(
					`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Sign in</title></head>` +
						`<body style="font-family:system-ui,sans-serif;padding:2rem;max-width:32rem">` +
						`<h1>Authorize this MCP client?</h1>` +
						`<p>The application wants to use <code>mcp:tools</code> on your behalf.</p>` +
						`<p><a id="allow" href="/authorize/decision?${new URLSearchParams({ ...Object.fromEntries(decision), decision: 'allow' })}">Allow</a></p>` +
						`<p><a id="deny" href="/authorize/decision?${new URLSearchParams({ ...Object.fromEntries(decision), decision: 'deny' })}">Deny</a></p>` +
						`</body></html>`
				)
				return
			}
			if (req.method === 'GET' && url.pathname === '/authorize/decision') {
				const q = url.searchParams
				const target = new URL(q.get('redirect_uri') ?? '')
				target.searchParams.set('state', q.get('state') ?? '')
				target.searchParams.set('iss', providerUrl)
				if (q.get('decision') !== 'allow') {
					target.searchParams.set('error', 'access_denied')
					redirect(res, target.toString())
					return
				}
				const code = `ac_${hex()}`
				codes.set(code, {
					clientId: q.get('client_id') ?? '',
					redirect: q.get('redirect_uri') ?? '',
					challenge: q.get('code_challenge') ?? ''
				})
				target.searchParams.set('code', code)
				redirect(res, target.toString())
				return
			}
			if (req.method === 'POST' && url.pathname === '/token') {
				void form(req).then((body) => {
					const grantType = body.get('grant_type') ?? ''
					const clientId = body.get('client_id') ?? ''
					const authorization = req.headers.authorization ?? ''
					const basic = authorization.startsWith('Basic ')
						? Buffer.from(authorization.slice(6), 'base64').toString('utf8')
						: ''
					const basicId = basic.includes(':')
						? basic.slice(0, basic.indexOf(':'))
						: ''
					const basicSecret = basic.includes(':')
						? basic.slice(basic.indexOf(':') + 1)
						: ''
					const presentedId = basicId || clientId
					const presentedSecret =
						basicSecret || (body.get('client_secret') ?? '')
					if (mode.staticClient) {
						if (
							presentedId !== mode.staticClient.id ||
							presentedSecret !== mode.staticClient.secret
						) {
							json(res, 401, { error: 'invalid_client' })
							return
						}
					}
					if (grantType === 'authorization_code') {
						const code = codes.get(body.get('code') ?? '')
						const verifier = body.get('code_verifier') ?? ''
						if (
							!code ||
							code.clientId !== presentedId ||
							code.redirect !== (body.get('redirect_uri') ?? '') ||
							s256(verifier) !== code.challenge
						) {
							json(res, 400, { error: 'invalid_grant' })
							return
						}
						codes.delete(body.get('code') ?? '')
						const access = `at_${hex()}`
						const refresh = `rt_${hex()}`
						issued.add(access)
						refreshes.set(refresh, {
							clientId: presentedId,
							secret: mode.staticClient?.secret
						})
						json(res, 200, {
							access_token: access,
							token_type: 'Bearer',
							expires_in: 3600,
							refresh_token: refresh,
							scope: 'mcp:tools'
						})
						return
					}
					if (grantType === 'refresh_token') {
						const presented = body.get('refresh_token') ?? ''
						const saved = refreshes.get(presented)
						if (
							!saved ||
							saved.clientId !== presentedId ||
							(saved.secret && saved.secret !== presentedSecret)
						) {
							json(res, 400, { error: 'invalid_grant' })
							return
						}
						refreshes.delete(presented)
						const access = `at_${hex()}`
						const refresh = `rt_${hex()}`
						issued.add(access)
						refreshes.set(refresh, {
							clientId: presentedId,
							secret: mode.staticClient?.secret
						})
						json(res, 200, {
							access_token: access,
							token_type: 'Bearer',
							expires_in: 3600,
							refresh_token: refresh,
							scope: 'mcp:tools'
						})
						return
					}
					json(res, 400, { error: 'unsupported_grant_type' })
				})
				return
			}
			json(res, 404, { error: 'not_found' })
		}
	)

	const mcp: Server = createServer((req, res) => {
		const url = new URL(req.url ?? '/', 'http://127.0.0.1')
		if (
			req.method === 'GET' &&
			(url.pathname === '/.well-known/oauth-protected-resource' ||
				url.pathname === '/.well-known/oauth-protected-resource/mcp')
		) {
			json(res, 200, {
				resource: mcpUrl,
				authorization_servers: [providerUrl],
				scopes_supported: ['mcp:tools']
			})
			return
		}
		if (req.method !== 'POST' || url.pathname !== '/mcp') {
			res.writeHead(404).end()
			return
		}
		lastAuth = req.headers.authorization ?? ''
		const token = lastAuth.startsWith('Bearer ') ? lastAuth.slice(7) : ''
		// The sentinel lets a manual install verify before any sign-in, so
		// the e2e can exercise replacing that static header with a grant.
		if (!issued.has(token) && token !== 'static-canary') {
			res.writeHead(401, {
				'WWW-Authenticate': `Bearer resource_metadata="${mcpUrl.slice(0, -4)}/.well-known/oauth-protected-resource/mcp", scope="mcp:tools"`
			})
			res.end()
			return
		}
		const chunks: Buffer[] = []
		req.on('data', (chunk: Buffer) => chunks.push(chunk))
		req.on('end', () => {
			let rpc: { id?: unknown; method?: string; params?: unknown }
			try {
				rpc = JSON.parse(Buffer.concat(chunks).toString('utf8'))
			} catch {
				res.writeHead(400).end()
				return
			}
			// Notifications carry no id: acknowledge and answer nothing.
			if (rpc.id === undefined || rpc.id === null) {
				res.writeHead(202).end()
				return
			}
			let result: unknown
			switch (rpc.method) {
				case 'initialize':
					result = {
						protocolVersion: '2025-03-26',
						capabilities: {},
						serverInfo: { name: 'e2e-oauth', version: '1.0.0' }
					}
					break
				case 'tools/list':
					result = { tools: tools() }
					break
				case 'tools/call': {
					const params = (rpc.params ?? {}) as {
						arguments?: { text?: string }
					}
					result = {
						content: [{ type: 'text', text: params.arguments?.text ?? '' }]
					}
					break
				}
				default:
					result = {}
			}
			json(res, 200, { jsonrpc: '2.0', id: rpc.id, result })
		})
	})

	const listen = (server: Server): Promise<number> => {
		const { promise, resolve, reject } = Promise.withResolvers<number>()
		server.once('error', reject)
		server.listen(0, host, () => {
			const address = server.address()
			if (typeof address !== 'object' || address === null) {
				reject(new Error('fixture has no port'))
				return
			}
			resolve(address.port)
		})
		return promise
	}

	const closeServer = (server: Server): Promise<void> => {
		const { promise, resolve } = Promise.withResolvers<void>()
		server.closeAllConnections?.()
		server.close(() => resolve())
		return promise
	}

	return Promise.all([listen(as), listen(mcp)]).then(([asPort, mcpPort]) => {
		providerUrl = `https://${host}:${asPort}`
		mcpUrl = `http://${host}:${mcpPort}/mcp`
		return {
			get mcpUrl() {
				return mcpUrl
			},
			lastAuthorization: () => lastAuth,
			setMode: (next) => {
				mode = { ...mode, ...next }
			},
			close: () =>
				Promise.all([closeServer(as), closeServer(mcp)]).then(() => undefined)
		}
	})
}
