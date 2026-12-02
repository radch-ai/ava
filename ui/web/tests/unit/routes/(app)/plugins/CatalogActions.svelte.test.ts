import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import CatalogActions from '#routes/plugins/CatalogActions.svelte'

afterEach(cleanup)

const entry = { name: 'io.demo/notes', title: 'Notes MCP' }
const supported = { ...entry, oauthSupported: true }

describe('CatalogActions', () => {
	it('offers Add then Connect when sign-in is supported', async () => {
		render(CatalogActions, {
			entry: supported,
			onadd: vi.fn(),
			onconnect: vi.fn()
		})

		const add = page.getByRole('button', { name: 'Add Notes MCP' })
		const connect = page.getByRole('button', { name: 'Connect Notes MCP' })
		await expect.element(add).toBeVisible()
		await expect.element(connect).toBeVisible()
		expect(
			add.element().compareDocumentPosition(connect.element()) &
				Node.DOCUMENT_POSITION_FOLLOWING
		).toBeTruthy()
	})

	it('offers Add only when capability is not proven', async () => {
		render(CatalogActions, {
			entry,
			onadd: vi.fn(),
			onconnect: vi.fn()
		})

		await expect
			.element(page.getByRole('button', { name: 'Add Notes MCP' }))
			.toBeVisible()
		expect(
			page.getByRole('button', { name: 'Connect Notes MCP' }).query()
		).toBeNull()
	})

	it('invokes the matching handler', async () => {
		const onadd = vi.fn()
		const onconnect = vi.fn()
		render(CatalogActions, {
			entry: supported,
			onadd,
			onconnect
		})

		await page.getByRole('button', { name: 'Add Notes MCP' }).click()
		await page.getByRole('button', { name: 'Connect Notes MCP' }).click()
		expect(onadd).toHaveBeenCalledTimes(1)
		expect(onconnect).toHaveBeenCalledTimes(1)
	})

	it('renders the detail-header labels at the larger size', async () => {
		render(CatalogActions, {
			entry: supported,
			size: 'sm',
			onadd: vi.fn(),
			onconnect: vi.fn()
		})

		await expect
			.element(page.getByRole('button', { name: 'Add plugin' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Connect' }))
			.toBeVisible()
	})

	it('disables both actions while a sign-in is starting', async () => {
		render(CatalogActions, {
			entry: supported,
			busyConnect: true,
			onadd: vi.fn(),
			onconnect: vi.fn()
		})

		await expect
			.element(page.getByRole('button', { name: 'Add Notes MCP' }))
			.toBeDisabled()
		await expect
			.element(page.getByRole('button', { name: 'Connect Notes MCP' }))
			.toBeDisabled()
	})
})
