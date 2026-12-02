import { setupServer } from 'msw/node'
import {
	afterAll,
	afterEach,
	beforeAll,
	describe,
	expect,
	it,
	vi
} from 'vitest'
import { createSeedData } from '#lib/mocks/data'
import { createHandlers } from '#lib/mocks/handlers'
import { getCatalogServer, getCatalogServers } from '#lib/services/catalog'

// The api client pulls the auth store, which pulls SvelteKit navigation;
// none of that belongs in a node test.
vi.mock('#lib/auth', () => ({
	authStore: {
		handleSessionExpired: vi.fn()
	}
}))

const server = setupServer(...createHandlers(createSeedData()))

beforeAll(() => server.listen({ onUnhandledFrame: 'error' }))
afterEach(() => server.resetHandlers())
afterAll(() => server.close())

// Shapes and paging as the service consumes them: 45 seeded registry
// entries and 45 featured entries, pages of 20 / 20 / 5, search by
// name substring. Cursors are opaque: traversal follows the returned
// nextCursor, never a literal encoding.
describe('catalog service', () => {
	it('returns the first page of 20 with the next cursor', async () => {
		const page = await getCatalogServers()
		expect(page.servers).toHaveLength(20)
		expect(page.servers[0]?.name).toBe('io.github/github-mcp-server')
		expect(page.nextCursor).not.toBe('')
	})

	it('traverses all pages by the returned cursors', async () => {
		const seen: string[] = []
		let cursor: string | undefined
		let pages = 0
		for (;;) {
			const page = await getCatalogServers(cursor ? { cursor } : {})
			seen.push(...page.servers.map((s) => s.name))
			pages++
			if (!page.nextCursor) break
			cursor = page.nextCursor
		}
		expect(pages).toBe(3)
		expect(seen).toHaveLength(45)
		expect(new Set(seen).size).toBe(45)
	})

	it('narrows by search', async () => {
		const page = await getCatalogServers({ search: 'context7' })
		expect(page.servers.map((s) => s.name)).toEqual(['io.upstash/context7'])
		expect(page.nextCursor).toBe('')
	})

	it('serves the featured dataset as its own listing', async () => {
		const first = await getCatalogServers({ source: 'featured' })
		expect(first.servers).toHaveLength(20)
		expect(first.servers[0]?.name).toBe('io.demo/featured-01')

		const seen: string[] = []
		let cursor: string | undefined = first.nextCursor
		seen.push(...first.servers.map((s) => s.name))
		while (cursor) {
			const page = await getCatalogServers({ source: 'featured', cursor })
			seen.push(...page.servers.map((s) => s.name))
			cursor = page.nextCursor
		}
		expect(seen).toHaveLength(45)
		// Featured membership is disjoint from the default registry
		// listing.
		const registry = await getCatalogServers({ search: 'featured-' })
		expect(registry.servers).toHaveLength(0)
	})

	it('rejects an unknown source', async () => {
		await expect(
			getCatalogServers({ source: 'glama' as never })
		).rejects.toThrow()
	})

	it('treats an empty source as the registry default, like the backend', async () => {
		const res = await fetch(
			'http://localhost/api/catalog/servers?source=&limit=1'
		)
		expect(res.status).toBe(200)
		const page = (await res.json()) as { servers: { name: string }[] }
		expect(page.servers[0]?.name).toBe('io.github/github-mcp-server')
	})

	it('rejects malformed cursors exactly like the backend', async () => {
		for (const cursor of [
			'f:0',
			'f:1e3',
			'f:0x10',
			'f: 5',
			'f:',
			'c1',
			// Past the last match: the backend bounds the offset by the
			// match count rather than answering an empty page.
			'f:45',
			'f:999'
		]) {
			const res = await fetch(
				`http://localhost/api/catalog/servers?source=featured&cursor=${encodeURIComponent(cursor)}`
			)
			expect(res.status).toBe(400)
		}
	})

	it('rejects a non-numeric or out-of-range limit like the backend', async () => {
		for (const limit of ['abc', '0', '500', '-1']) {
			const res = await fetch(
				`http://localhost/api/catalog/servers?limit=${limit}`
			)
			expect(res.status).toBe(400)
		}
		const res = await fetch('http://localhost/api/catalog/servers?limit=5')
		expect(res.status).toBe(200)
		const page = (await res.json()) as { servers: unknown[] }
		expect(page.servers).toHaveLength(5)
	})

	it('answers an empty install name with a 400, like the backend', async () => {
		const res = await fetch('http://localhost/api/catalog/install?name=')
		expect(res.status).toBe(400)
	})

	it('serves one entry’s detail with the published version', async () => {
		const detail = await getCatalogServer('io.upstash/context7')
		expect(detail.name).toBe('io.upstash/context7')
		expect(detail.version).toBe('2.1.0')
		expect(detail.transports).toEqual(['http'])
		expect(detail.websiteUrl).toBe('https://context7.com')
		// The detail carries the fuller description, not the clipped
		// listing line.
		expect(detail.description?.length ?? 0).toBeGreaterThan(80)
	})

	it('a missing entry is a 404, not an empty detail', async () => {
		await expect(getCatalogServer('io.github/missing')).rejects.toThrow()
	})
})
