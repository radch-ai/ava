import { beforeEach, describe, expect, it, vi } from 'vitest'
import type {
	CatalogInstallTemplate,
	CatalogServerDetail,
	GetCatalogServersResponse
} from '#lib/types/catalog'

vi.mock('#lib/services/api', () => ({
	api: {
		get: vi.fn()
	}
}))

import { type ApiResponsePromise, api } from '#lib/services/api'
import {
	getCatalogInstall,
	getCatalogServer,
	getCatalogServers
} from '#lib/services/catalog'

const page: GetCatalogServersResponse = {
	servers: [{ name: 'io.demo/example', title: 'Example' }],
	nextCursor: 'next-page'
}

const detail: CatalogServerDetail = {
	name: 'io.demo/example',
	title: 'Example',
	description: 'An example catalog entry.',
	version: '1.2.3',
	transports: ['http'],
	websiteUrl: 'https://example.com'
}

const install: CatalogInstallTemplate = {
	name: 'io.demo/example',
	installName: 'Example',
	transports: ['http'],
	remote: { url: 'http://127.0.0.1:3520/mcp', headerNames: ['Authorization'] }
}

function mockJson<T>(value: T): void {
	vi.mocked(api.get).mockReturnValue({
		json: async () => value
	} as ApiResponsePromise)
}

function mockJsonError(error: Error): void {
	vi.mocked(api.get).mockReturnValue({
		json: async () => Promise.reject(error)
	} as ApiResponsePromise)
}

describe('catalog service', () => {
	beforeEach(() => {
		vi.clearAllMocks()
	})

	it('pages the default listing with a 20-entry limit', async () => {
		mockJson(page)

		await expect(getCatalogServers()).resolves.toEqual(page)

		expect(api.get).toHaveBeenCalledWith('catalog/servers', {
			retry: { limit: 0 },
			searchParams: { limit: '20' }
		})
	})

	it('forwards explicit filters as query strings', async () => {
		mockJson(page)

		await expect(
			getCatalogServers({
				source: 'featured',
				search: 'context',
				cursor: 'next-page',
				limit: 5
			})
		).resolves.toEqual(page)

		expect(api.get).toHaveBeenCalledWith('catalog/servers', {
			retry: { limit: 0 },
			searchParams: {
				source: 'featured',
				search: 'context',
				cursor: 'next-page',
				limit: '5'
			}
		})
	})

	it('omits absent and empty optional filters', async () => {
		mockJson(page)

		await getCatalogServers({ search: '', cursor: '' })

		expect(api.get).toHaveBeenCalledWith('catalog/servers', {
			retry: { limit: 0 },
			searchParams: { limit: '20' }
		})
	})

	it('fetches one entry detail', async () => {
		mockJson(detail)

		await expect(getCatalogServer('io.demo/example')).resolves.toEqual(detail)

		expect(api.get).toHaveBeenCalledWith('catalog/server', {
			retry: { limit: 0 },
			searchParams: { name: 'io.demo/example' }
		})
	})

	it('fetches one entry install template', async () => {
		mockJson(install)

		await expect(getCatalogInstall('io.demo/example')).resolves.toEqual(install)

		expect(api.get).toHaveBeenCalledWith('catalog/install', {
			retry: { limit: 0 },
			searchParams: { name: 'io.demo/example' }
		})
	})

	it('propagates listing JSON failures', async () => {
		const error = new Error('registry unavailable')
		mockJsonError(error)

		await expect(getCatalogServers()).rejects.toThrow('registry unavailable')
	})

	it('propagates detail JSON failures', async () => {
		const error = new Error('detail unavailable')
		mockJsonError(error)

		await expect(getCatalogServer('io.demo/example')).rejects.toThrow(
			'detail unavailable'
		)
	})

	it('propagates install template JSON failures', async () => {
		const error = new Error('install unavailable')
		mockJsonError(error)

		await expect(getCatalogInstall('io.demo/example')).rejects.toThrow(
			'install unavailable'
		)
	})
})
