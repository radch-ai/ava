import { afterEach, describe, expect, it } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { ThreadItem } from '#lib/types/agent'
import ReportCard from '#routes/agent/[agentId]/ReportCard.svelte'

function reportItem(overrides?: Partial<ThreadItem>): ThreadItem {
	return {
		id: 'report-1',
		role: 'user',
		isHost: true,
		subagentResult: {
			executionId: 'exec-9',
			subagent: 'Researcher',
			status: 'completed'
		},
		content:
			'[subagent result · Researcher · completed · execution exec-9]\nProvider A wins on price.',
		...overrides
	}
}

describe('ReportCard', () => {
	afterEach(async () => {
		cleanup()
	})

	it('shows name, status and the text after the header line', async () => {
		render(ReportCard, { item: reportItem() })

		await expect.element(page.getByText('Researcher')).toBeVisible()
		await expect.element(page.getByText('completed')).toBeVisible()
		await expect
			.element(page.getByText('Provider A wins on price.'))
			.toBeVisible()
		expect(document.body.textContent ?? '').not.toContain('[subagent result')
	})

	it('shows a failed status and the reason as the body', async () => {
		render(ReportCard, {
			item: reportItem({
				id: 'report-2',
				subagentResult: {
					executionId: 'exec-9',
					subagent: 'Researcher',
					status: 'failed'
				},
				content:
					'[subagent result · Researcher · failed · execution exec-9]\nthe child provider exploded'
			})
		})

		await expect.element(page.getByText('failed')).toBeVisible()
		await expect
			.element(page.getByText('the child provider exploded'))
			.toBeVisible()
	})
})
