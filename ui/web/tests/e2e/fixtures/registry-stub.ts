/**
 * tests/e2e/fixtures/registry-stub.ts
 *
 * A minimal MCP Registry for hermetic real-backend e2e: the two
 * upstream shapes the catalog service consumes (backend/internal/
 * api/catalog — service.go's registryPage, refresh.go's
 * resolveLatest), served with deterministic content so assertions
 * never drift with the live registry. `just test-ui-e2e` starts it on
 * 127.0.0.1:13519 via the optional port argument (standalone default
 * 3519) and points ava at it through AVA_MCP_REGISTRY_URL.
 *
 *   GET /v0.1/servers?version=latest&limit&search&cursor — one page
 *        of { servers, metadata: { nextCursor } }; the cursor walks a
 *        fixed 25-entry set (page two exists at the wire's page size
 *        of 20) and includes the GitHub entry the specs name.
 *   GET /v0.1/servers/{name}/versions/latest — one entry echoing the
 *        requested name with pinned facts (version 1.0.0, one http
 *        remote — the install template's http branch); unknown names
 *        404 like the registry does.
 *
 * Node built-ins only.
 */
import { createServer } from 'node:http'

interface RegistryEntry {
	server: {
		name: string
		title: string
		description: string
		version: string
		websiteUrl: string
		repository: { url: string }
		remotes: Array<{
			type: string
			url: string
			headers: Array<{ type: string; name: string; value: string }>
		}>
		icons: Array<{ src: string }>
		packages: unknown[]
	}
	_meta: {
		'io.modelcontextprotocol.registry/official': { status: string }
	}
}

function entry(name: string, title: string): RegistryEntry {
	return {
		server: {
			name,
			title,
			description: `Deterministic registry entry ${title} for hermetic e2e.`,
			version: '1.0.0',
			websiteUrl: 'https://example.com',
			repository: { url: 'https://github.com/example/repo' },
			remotes: [
				{
					type: 'streamable-http',
					url: 'http://127.0.0.1:3520/mcp',
					headers: [{ type: 'named', name: 'Authorization', value: '{token}' }]
				}
			],
			icons: [],
			packages: []
		},
		_meta: {
			'io.modelcontextprotocol.registry/official': { status: 'active' }
		}
	}
}

/** The fixed listing: entry 0 is the GitHub row the specs name. */
const LISTING = Array.from(
	{ length: 25 },
	(_, i): RegistryEntry =>
		i === 0
			? entry('io.github.github/github-mcp-server', 'GitHub')
			: entry(`io.demo/stub-${String(i).padStart(2, '0')}`, `Stub ${i}`)
)

const DEFAULT_PORT = 3519

function parsePort(raw: string | undefined): number {
	if (raw === undefined) return DEFAULT_PORT
	if (!/^\d+$/.test(raw)) {
		throw new Error(`invalid port: ${raw} (expected 1-65535)`)
	}
	const port = Number(raw)
	if (port < 1 || port > 65535) {
		throw new Error(`invalid port: ${raw} (expected 1-65535)`)
	}
	return port
}

const server = createServer((req, res) => {
	const url = new URL(req.url ?? '/', 'http://127.0.0.1')
	const send = (status: number, body: unknown): void => {
		res.writeHead(status, { 'Content-Type': 'application/json' })
		res.end(JSON.stringify(body))
	}

	if (req.method === 'GET' && url.pathname === '/v0.1/servers') {
		// The service always asks version=latest and a page size; the
		// cursor is opaque to the client, so an index suffices.
		const limit = Math.max(1, Number(url.searchParams.get('limit') ?? 20))
		const from = Number(url.searchParams.get('cursor') ?? 0)
		const search = (url.searchParams.get('search') ?? '').toLowerCase()
		const matched = LISTING.filter(
			(row) =>
				!search ||
				row.server.name.toLowerCase().includes(search) ||
				row.server.title.toLowerCase().includes(search)
		)
		const page = matched.slice(from, from + limit)
		const next =
			from + limit < matched.length ? String(from + limit) : undefined
		send(200, {
			servers: page,
			metadata: next === undefined ? {} : { nextCursor: next }
		})
		return
	}

	const latest = /^\/v0\.1\/servers\/(.+)\/versions\/latest$/.exec(url.pathname)
	if (req.method === 'GET' && latest) {
		// A malformed escape would throw out of the listener and take
		// the process down; the registry 404s such names.
		let name: string
		try {
			name = decodeURIComponent(latest[1])
		} catch {
			send(404, { message: 'Not found' })
			return
		}
		// Every requested name resolves: the featured snapshot drives
		// which entries the UI asks about, and the stub echoes the
		// name back with pinned facts rather than tracking the
		// snapshot's curated set.
		send(
			200,
			entry(
				name,
				name === 'io.github.github/github-mcp-server' ? 'GitHub' : name
			)
		)
		return
	}

	send(404, { message: 'Not found' })
})

if (import.meta.main) {
	let port: number
	try {
		port = parsePort(process.argv[2])
	} catch (error) {
		console.error(
			`registry stub failed: ${error instanceof Error ? error.message : String(error)}`
		)
		process.exit(1)
	}
	const listeningUrl = `http://127.0.0.1:${port}`
	server.on('error', (error) => {
		console.error(
			`registry stub failed to bind ${listeningUrl}: ${error instanceof Error ? error.message : String(error)}`
		)
		process.exit(1)
	})
	server.listen(port, '127.0.0.1', () => {
		console.log(`registry stub listening on ${listeningUrl}`)
	})
	process.on('SIGTERM', () => {
		server.close(() => process.exit(0))
	})
}
