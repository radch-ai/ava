import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { CatalogServer } from '#lib/types/catalog'
import { encodeCatalogSlug } from '#lib/utils/catalog-slug'
import CatalogEntry from '#routes/plugins/CatalogEntry.svelte'

vi.mock('$app/paths', () => ({
	resolve: (path: string, params?: Record<string, string>) =>
		path
			.replace(/^\/\(app\)/, '')
			.replace(/\[(\w+)\]/g, (_match, key: string) => params?.[key] ?? '')
}))

const entry: CatalogServer = {
	name: 'io.demo/entry',
	title: 'Demo Entry',
	description: 'A deterministic catalog entry.'
}

// Deterministic image sources: tests must not depend on network state.
const brokenIcon: CatalogServer = {
	...entry,
	iconUrl: 'data:image/png;base64,AAAA'
}

const validIcon: CatalogServer = {
	...entry,
	iconUrl:
		'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='
}

describe('CatalogEntry', () => {
	afterEach(() => {
		cleanup()
	})

	it('renders the shared fallback icon when none is published', async () => {
		render(CatalogEntry, { server: entry, onadd: vi.fn() })

		await expect.element(page.getByText('Demo Entry')).toBeVisible()
		expect(document.querySelector('img[data-slot=avatar-image]')).toBeNull()
		expect(document.querySelector('[data-slot=avatar-fallback]')).not.toBeNull()
	})

	it('swaps a broken remote icon for the fallback', async () => {
		render(CatalogEntry, { server: brokenIcon, onadd: vi.fn() })

		await vi.waitFor(() => {
			expect(
				document.querySelector('[data-slot=avatar-fallback]')
			).not.toBeNull()
		})
		const icon = document.querySelector<HTMLImageElement>(
			'img[data-slot=avatar-image]'
		)
		expect(icon?.style.display).toBe('none')
	})

	it('shows a loaded remote icon instead of the fallback', async () => {
		render(CatalogEntry, { server: validIcon, onadd: vi.fn() })

		await vi.waitFor(() => {
			const icon = document.querySelector<HTMLImageElement>(
				'img[data-slot=avatar-image]'
			)
			expect(icon?.style.display).toBe('block')
		})
		expect(document.querySelector('[data-slot=avatar-fallback]')).toBeNull()
	})

	it('names the add button after the entry it installs', async () => {
		const onadd = vi.fn()
		render(CatalogEntry, { server: entry, onadd })

		await page.getByRole('button', { name: 'Add Demo Entry' }).click()
		expect(onadd).toHaveBeenCalledTimes(1)
	})

	it('links the entry identity to its detail page and keeps + separate', async () => {
		const onadd = vi.fn()
		render(CatalogEntry, { server: entry, onadd })

		const link = page.getByRole('link', { name: 'Demo Entry', exact: true })
		await expect
			.element(link)
			.toHaveAttribute(
				'href',
				`/plugins/catalog/${encodeCatalogSlug('io.demo/entry')}`
			)

		// The add control is a sibling button, never nested in the link:
		// adding must not navigate.
		await page.getByRole('button', { name: 'Add Demo Entry' }).click()
		expect(onadd).toHaveBeenCalledTimes(1)
	})

	it('never offers Connect without a handler', async () => {
		render(CatalogEntry, {
			server: { ...entry, oauthSupported: true },
			onadd: vi.fn()
		})

		expect(page.getByRole('button', { name: /^Connect / }).query()).toBeNull()
	})

	it('disables the add button while the template resolves', async () => {
		render(CatalogEntry, { server: entry, onadd: vi.fn(), busy: true })

		await expect
			.element(page.getByRole('button', { name: 'Add Demo Entry' }))
			.toBeDisabled()
	})
})
