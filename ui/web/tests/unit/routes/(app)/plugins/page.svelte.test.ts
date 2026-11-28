import { describe, expect, it } from 'vitest'
import { page } from 'vitest/browser'
import { render } from 'vitest-browser-svelte'
import PluginsPage from '#routes/plugins/+page.svelte'

// The index is the overview description only: installed servers and
// builtins live in the layout sidebar, switches live on the detail
// pages, and adding/editing live in the dialog.

describe('plugins index page', () => {
	it('renders the overview description', async () => {
		render(PluginsPage)

		await expect
			.element(
				page.getByText(/Tools your agents can use\. Disabling a tool globally/)
			)
			.toBeVisible()
		await expect
			.element(page.getByText(/Built-in tools are enabled by default/))
			.toBeVisible()
	})
})
