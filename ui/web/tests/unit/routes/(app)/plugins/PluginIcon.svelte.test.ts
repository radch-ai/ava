import { afterEach, describe, expect, it, vi } from 'vitest'
import { cleanup, render } from 'vitest-browser-svelte'
import PluginIcon from '#routes/plugins/PluginIcon.svelte'

// Deterministic image sources: tests must not depend on network state.
const brokenIcon = 'data:image/png;base64,AAAA'
const validIcon =
	'data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=='

describe('PluginIcon', () => {
	afterEach(() => {
		cleanup()
	})

	// One icon slot serves every installed page: navigating between two
	// servers swaps the URL on a live component, and a previously loaded
	// icon must not mask a broken one that replaces it.
	it('shows the fallback when a loaded icon is replaced by a broken one', async () => {
		const view = render(PluginIcon, { url: validIcon })
		await vi.waitFor(() => {
			expect(
				document.querySelector<HTMLImageElement>('img[data-slot=avatar-image]')
					?.style.display
			).toBe('block')
		})

		view.rerender({ url: brokenIcon })

		await vi.waitFor(() => {
			expect(
				document.querySelector('[data-slot=avatar-fallback]')
			).not.toBeNull()
		})
	})
})
