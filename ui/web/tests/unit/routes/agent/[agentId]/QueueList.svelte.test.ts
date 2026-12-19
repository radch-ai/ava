import { afterEach, describe, expect, it, vi } from 'vitest'
import { page, userEvent } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { QueueItem } from '#lib/types/gen/wstypes.gen'
import QueueListTestWrapper from './QueueListTestWrapper.svelte'

function queued(overrides: Partial<QueueItem> = {}): QueueItem {
	return {
		id: 'q-1',
		content: 'fix parser',
		kind: 'prompt',
		status: 'queued',
		...overrides
	}
}

function pausedFailed(overrides: Partial<QueueItem> = {}): QueueItem {
	return queued({
		id: 'q-2',
		status: 'paused',
		pause_reason: 'model failed',
		...overrides
	})
}

describe('QueueList', () => {
	afterEach(async () => {
		cleanup()
	})

	it('renders queued rows with edit before send and calls both actions', async () => {
		const onedit = vi.fn()
		const onsendnow = vi.fn()
		const { container } = render(QueueListTestWrapper, {
			items: [queued()],
			onedit,
			onsendnow
		})

		const buttons = Array.from(container.querySelectorAll('button'))
		expect(buttons.map((button) => button.getAttribute('aria-label'))).toEqual([
			'Edit queued entry',
			'Send now'
		])
		await expect
			.element(page.getByRole('button', { name: 'Edit queued entry' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Send now' }))
			.toBeVisible()

		await page.getByRole('button', { name: 'Edit queued entry' }).click()
		expect(onedit).toHaveBeenCalledWith('q-1')
		await page.getByRole('button', { name: 'Send now' }).click()
		expect(onsendnow).toHaveBeenCalledWith('q-1')
	})

	it('renders paused rows with the alert tooltip and starts edit from both controls', async () => {
		const onedit = vi.fn()
		const onsendnow = vi.fn()
		render(QueueListTestWrapper, {
			items: [pausedFailed()],
			onedit,
			onsendnow
		})

		await expect
			.element(page.getByRole('button', { name: 'Send now' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: 'Edit queued entry' }))
			.toBeVisible()
		const resend = page.getByRole('button', { name: 'Edit and resend' })
		await expect.element(resend).toBeVisible()
		const alertButton = await resend.element()
		expect(alertButton.querySelector('svg')?.getAttribute('class')).toMatch(
			/circle-alert/
		)

		await userEvent.hover(alertButton)
		await expect
			.element(page.getByText('Pause reason: model failed.'))
			.toBeVisible()
		await expect.element(page.getByText('Edit and resend')).toBeVisible()

		await resend.click()
		expect(onedit).toHaveBeenCalledWith('q-2')
		await page.getByRole('button', { name: 'Edit queued entry' }).click()
		expect(onedit).toHaveBeenCalledWith('q-2')
		expect(onsendnow).not.toHaveBeenCalled()
	})

	it('disables only the pending item row controls', async () => {
		render(QueueListTestWrapper, {
			items: [
				queued({ id: 'q-1', content: 'first queued' }),
				queued({ id: 'q-2', content: 'second queued' })
			],
			pendingIds: ['q-2'],
			onedit: vi.fn(),
			onsendnow: vi.fn()
		})

		const firstRow = (await page.getByText('first queued').element()).closest(
			'li'
		)
		const secondRow = (await page.getByText('second queued').element()).closest(
			'li'
		)
		expect(firstRow).not.toBeNull()
		expect(secondRow).not.toBeNull()
		const firstButtons = Array.from(firstRow?.querySelectorAll('button') ?? [])
		const secondButtons = Array.from(
			secondRow?.querySelectorAll('button') ?? []
		)
		expect(firstButtons).toHaveLength(2)
		expect(secondButtons).toHaveLength(2)
		for (const button of firstButtons) {
			expect((button as HTMLButtonElement).disabled).toBe(false)
		}
		for (const button of secondButtons) {
			expect((button as HTMLButtonElement).disabled).toBe(true)
		}
	})

	it('renders the hold line only while held and has no next row', async () => {
		const hold =
			'Held — send a prompt or use send on a queued entry to continue.'
		const { rerender } = render(QueueListTestWrapper, {
			items: [queued()],
			held: true,
			onedit: vi.fn(),
			onsendnow: vi.fn()
		})

		await expect.element(page.getByText(hold)).toBeVisible()
		expect(page.getByText('Next').elements()).toHaveLength(0)

		await rerender({
			items: [queued()],
			held: false,
			onedit: vi.fn(),
			onsendnow: vi.fn()
		})
		await expect.element(page.getByText(hold)).not.toBeInTheDocument()
	})
})
