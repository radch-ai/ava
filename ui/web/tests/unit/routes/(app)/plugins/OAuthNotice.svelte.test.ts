import { afterEach, describe, expect, it } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import OAuthNotice from '#routes/plugins/OAuthNotice.svelte'

afterEach(cleanup)

describe('OAuthNotice', () => {
	it('renders a failure as an alert', async () => {
		render(OAuthNotice, {
			notice: {
				kind: 'error',
				message: 'Connecting Notes MCP failed: Sign-in was declined.'
			}
		})

		await expect
			.element(page.getByRole('alert'))
			.toHaveTextContent('Connecting Notes MCP failed: Sign-in was declined.')
	})

	it('renders success as a status', async () => {
		render(OAuthNotice, {
			notice: { kind: 'success', message: 'Connected successfully' }
		})

		await expect
			.element(page.getByRole('status'))
			.toHaveTextContent('Connected successfully')
	})
})
