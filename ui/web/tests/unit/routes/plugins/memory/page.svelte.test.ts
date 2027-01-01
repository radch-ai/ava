import type { Component } from 'svelte'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import type { MemoryConfig, MemoryUpdateResponse } from '#lib/types/memory'
import MemoryPage from '#routes/plugins/memory/+page.svelte'

vi.mock('#lib/services/memory', () => ({
	saveMemory: vi.fn(),
	testMemoryConnection: vi.fn(),
	checkMemoryUpdates: vi.fn(),
	applyMemoryUpdate: vi.fn(),
	deleteMemoryApiKey: vi.fn()
}))

// ModelSelector loads the shared catalogue; the fake keeps the page off
// the network.
vi.mock('#lib/services/providers', () => ({
	getModels: vi.fn(async () => ({ groups: [] }))
}))

// The page re-fetches `memory:config` after a save or key removal; the
// reload itself is simulated by rerendering with the response data.
vi.mock('$app/navigation', () => ({
	invalidate: vi.fn()
}))

import {
	applyMemoryUpdate,
	checkMemoryUpdates,
	deleteMemoryApiKey,
	saveMemory,
	testMemoryConnection
} from '#lib/services/memory'
import { invalidate } from '$app/navigation'

interface TestPageData {
	config: MemoryConfig | null
	defaultRuntimePath: string
	localSupported: boolean
	error: string | null
}

// The page's real data prop is the generated load type; this narrower
// test shape is structurally identical for the states exercised here.
const TestMemoryPage = MemoryPage as unknown as Component<{
	data: TestPageData
}>

const OFF: MemoryConfig = {
	mode: 'off',
	external: { apiKeySet: false },
	local: { installIfMissing: false, avaProvisioned: false }
}

const EXTERNAL: MemoryConfig = {
	mode: 'external',
	external: { baseUrl: 'https://hindsight.example.com', apiKeySet: true },
	local: { installIfMissing: false, avaProvisioned: false }
}

const LOCAL_PROVISIONED: MemoryConfig = {
	mode: 'local',
	external: { apiKeySet: false },
	local: {
		runtimePath: '/var/lib/ava/hindsight',
		installIfMissing: true,
		avaProvisioned: true
	}
}

function createData(overrides: Partial<TestPageData> = {}): TestPageData {
	return {
		config: OFF,
		defaultRuntimePath: '/var/lib/ava/hindsight',
		localSupported: true,
		error: null,
		...overrides
	}
}

function snapshotOf(config: MemoryConfig) {
	return {
		config,
		defaultRuntimePath: '/var/lib/ava/hindsight',
		localSupported: true
	}
}

describe('memory page', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		vi.mocked(invalidate).mockResolvedValue(undefined)
		vi.mocked(testMemoryConnection).mockResolvedValue({
			ok: true,
			message: 'Connected.'
		})
		vi.mocked(saveMemory).mockResolvedValue(snapshotOf(EXTERNAL))
	})

	afterEach(async () => {
		cleanup()
	})

	it('defaults to Off: no test button, no import section', async () => {
		render(TestMemoryPage, { data: createData() })

		await expect
			.element(page.getByRole('button', { name: 'Save' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Test connection' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: 'Import history' }))
			.not.toBeInTheDocument()
	})

	it('reveals the external connection fields on selection', async () => {
		render(TestMemoryPage, { data: createData() })

		await page.getByText('External HTTP').click()

		await expect.element(page.getByLabelText('Base URL')).toBeVisible()
		await expect
			.element(page.getByLabelText('API key', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Test connection' }))
			.toBeVisible()
	})

	it('reveals the local runtime fields on selection', async () => {
		render(TestMemoryPage, { data: createData() })

		await page.getByText('Local runtime', { exact: true }).click()

		await expect.element(page.getByLabelText('Runtime path')).toBeVisible()
		await expect.element(page.getByText(/Install if missing/)).toBeVisible()
		await expect.element(page.getByText('Memory model')).toBeVisible()
	})

	it('disables Local runtime where the server cannot run it', async () => {
		render(TestMemoryPage, { data: createData({ localSupported: false }) })

		await expect
			.element(page.getByRole('radio', { name: 'Local runtime' }))
			.toBeDisabled()
		await expect.element(page.getByRole('radio', { name: 'Off' })).toBeEnabled()
		await expect
			.element(page.getByRole('radio', { name: 'External HTTP' }))
			.toBeEnabled()
		await expect
			.element(
				page.getByTitle(
					'Supported on Linux only — use External HTTP on this platform.'
				)
			)
			.toBeVisible()

		// A disabled radio makes its label's text non-actionable for the
		// driver too; force the click to prove it selects nothing.
		await page
			.getByText('Local runtime', { exact: true })
			.click({ force: true })
		await expect
			.element(page.getByLabelText('Runtime path'))
			.not.toBeInTheDocument()

		await page.getByText('External HTTP').click()
		await expect.element(page.getByLabelText('Base URL')).toBeVisible()
	})

	it('shows the stored-key placeholder, never the key', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await expect
			.element(page.getByLabelText('API key', { exact: true }))
			.toHaveAttribute('placeholder', 'Stored — leave blank to keep')
	})

	it('clears a stale test result when the draft target changes', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Test connection' }).click()
		await expect.element(page.getByText('Connected.')).toBeVisible()

		await page.getByLabelText('Base URL').fill('https://other.example.com')
		await expect.element(page.getByText('Connected.')).not.toBeInTheDocument()
	})

	it('saves through one PUT without a client-side pre-test', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => expect(saveMemory).toHaveBeenCalled())
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('memory:config')
		)
		expect(testMemoryConnection).not.toHaveBeenCalled()
		expect(vi.mocked(saveMemory).mock.calls[0][0]).toMatchObject({
			mode: 'external',
			external: { baseUrl: 'https://hindsight.example.com', apiKey: '' },
			local: { runtimePath: '', installIfMissing: false }
		})
		expect(vi.mocked(saveMemory).mock.calls[0][0].local.model).toBeUndefined()
	})

	it('shows the server save failure and keeps the draft', async () => {
		vi.mocked(saveMemory).mockRejectedValue(
			new Error('Hindsight rejected the API key')
		)
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(page.getByText('Hindsight rejected the API key'))
			.toBeVisible()
		expect(testMemoryConnection).not.toHaveBeenCalled()
		expect(invalidate).not.toHaveBeenCalled()
	})

	it('saves Off without a connection test', async () => {
		render(TestMemoryPage, { data: createData() })

		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => expect(saveMemory).toHaveBeenCalled())
		expect(testMemoryConnection).not.toHaveBeenCalled()
		expect(vi.mocked(saveMemory).mock.calls[0][0]).toMatchObject({
			mode: 'off'
		})
	})

	it('clears a stale connection result when switching away', async () => {
		vi.mocked(saveMemory).mockResolvedValue(snapshotOf(OFF))
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Test connection' }).click()
		await expect.element(page.getByText('Connected.')).toBeVisible()

		await page.getByText('Off', { exact: true }).click()
		await expect.element(page.getByText('Connected.')).not.toBeInTheDocument()

		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => expect(saveMemory).toHaveBeenCalled())
		await expect.element(page.getByText('Connected.')).not.toBeInTheDocument()
	})

	it('offers updates only for a saved ava-provisioned local runtime', async () => {
		render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.toBeVisible()

		cleanup()
		render(TestMemoryPage, {
			data: createData({
				config: {
					...LOCAL_PROVISIONED,
					local: { ...LOCAL_PROVISIONED.local, avaProvisioned: false }
				}
			})
		})
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.not.toBeInTheDocument()
	})

	it('replaces Check with the Update action and official release link while an update is available', async () => {
		vi.mocked(checkMemoryUpdates).mockResolvedValue({
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		})
		render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})

		await page.getByRole('button', { name: 'Check for updates' }).click()
		await expect
			.element(page.getByText('Update available: 0.4.12 → 0.4.13'))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: 'Update to 0.4.13' }))
			.toBeVisible()
		const notes = page.getByRole('link', { name: 'Release notes' })
		await expect
			.element(notes)
			.toHaveAttribute(
				'href',
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
			)
		await expect.element(notes).toHaveAttribute('target', '_blank')
		await expect.element(notes).toHaveAttribute('rel', 'noopener noreferrer')
	})

	it('restores Check and clears the offer after a successful update', async () => {
		vi.mocked(checkMemoryUpdates).mockResolvedValue({
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		})
		vi.mocked(applyMemoryUpdate).mockResolvedValue({
			result: { ok: true, message: 'Updated Hindsight 0.4.12 → 0.4.13.' },
			version: '0.4.13'
		})
		render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})

		await page.getByRole('button', { name: 'Check for updates' }).click()
		await page.getByRole('button', { name: 'Update to 0.4.13' }).click()

		await expect
			.element(page.getByText('Updated Hindsight 0.4.12 → 0.4.13.'))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Update to 0.4.13' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('link', { name: 'Release notes' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.toBeVisible()
	})

	it('keeps a failed update honest and retryable against the saved target', async () => {
		vi.mocked(checkMemoryUpdates).mockResolvedValue({
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		})
		vi.mocked(applyMemoryUpdate).mockResolvedValue({
			result: {
				ok: false,
				message: 'Update to 0.4.13 failed: runtime did not answer.'
			},
			version: '0.4.12'
		})
		render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})

		await page.getByRole('button', { name: 'Check for updates' }).click()
		await page.getByRole('button', { name: 'Update to 0.4.13' }).click()

		await expect
			.element(
				page.getByText('Update to 0.4.13 failed: runtime did not answer.')
			)
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Update to 0.4.13' }))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.not.toBeInTheDocument()
	})

	it('disables conflicting controls while an update action is in flight', async () => {
		vi.mocked(checkMemoryUpdates).mockResolvedValue({
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		})
		const { promise: applyInFlight, resolve: resolveApply } =
			Promise.withResolvers<MemoryUpdateResponse>()
		vi.mocked(applyMemoryUpdate).mockReturnValue(applyInFlight)
		render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})

		await page.getByRole('button', { name: 'Check for updates' }).click()
		const update = page.getByRole('button', { name: 'Update to 0.4.13' })
		await expect.element(update).toBeVisible()
		await update.click()

		await expect
			.element(page.getByRole('button', { name: 'Save' }))
			.toBeDisabled()
		await expect.element(update).toBeDisabled()

		resolveApply({
			result: { ok: true, message: 'Updated.' },
			version: '0.4.13'
		})
		await expect
			.element(page.getByRole('button', { name: 'Save' }))
			.toBeEnabled()
	})

	it('invalidates update feedback when a different target is saved', async () => {
		vi.mocked(checkMemoryUpdates).mockResolvedValue({
			updateAvailable: true,
			currentVersion: '0.4.12',
			latestVersion: '0.4.13',
			releaseUrl:
				'https://github.com/vectorize-io/hindsight/releases/tag/v0.4.13'
		})
		const view = render(TestMemoryPage, {
			data: createData({ config: LOCAL_PROVISIONED })
		})
		vi.mocked(invalidate).mockImplementation(async () => {
			await view.rerender({
				data: createData({
					config: {
						...LOCAL_PROVISIONED,
						local: { ...LOCAL_PROVISIONED.local, runtimePath: '/srv/other' }
					}
				})
			})
		})

		await page.getByRole('button', { name: 'Check for updates' }).click()
		await expect
			.element(page.getByRole('link', { name: 'Release notes' }))
			.toBeVisible()

		await page.getByLabelText('Runtime path').fill('/srv/other')
		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => expect(invalidate).toHaveBeenCalled())
		await expect
			.element(page.getByRole('link', { name: 'Release notes' }))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByRole('button', { name: 'Check for updates' }))
			.toBeVisible()
	})

	it('offers key removal only while one is stored', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })
		await expect
			.element(page.getByRole('button', { name: 'Remove stored API key' }))
			.toBeVisible()

		await page.getByText('Off', { exact: true }).click()
		await expect
			.element(page.getByRole('button', { name: 'Remove stored API key' }))
			.not.toBeInTheDocument()
	})

	it('removes the stored key immediately after confirmation', async () => {
		vi.mocked(deleteMemoryApiKey).mockResolvedValue(undefined)
		const view = render(TestMemoryPage, {
			data: createData({ config: EXTERNAL })
		})
		vi.mocked(invalidate).mockImplementation(async () => {
			await view.rerender({
				data: createData({
					config: {
						...EXTERNAL,
						external: { ...EXTERNAL.external, apiKeySet: false }
					}
				})
			})
		})
		await page.getByLabelText('Base URL').fill('https://draft.example.com')

		await page.getByRole('button', { name: 'Remove stored API key' }).click()
		await expect
			.element(page.getByText(/takes effect immediately/))
			.toBeVisible()
		await page.getByRole('button', { name: 'Remove key' }).click()

		await vi.waitFor(() => expect(deleteMemoryApiKey).toHaveBeenCalledTimes(1))
		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('memory:config')
		)
		// The dialog never outlives its action.
		await expect
			.element(page.getByText(/takes effect immediately/))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByLabelText('API key', { exact: true }))
			.toHaveAttribute('placeholder', 'Paste API key (optional)')
		// The removal deletes the credential, not the rest of the draft.
		await expect
			.element(page.getByLabelText('Base URL'))
			.toHaveValue('https://draft.example.com')
	})

	it('keeps the stored-key state when removal fails', async () => {
		vi.mocked(deleteMemoryApiKey).mockRejectedValue(new Error('vault sealed'))
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Remove stored API key' }).click()
		await page.getByRole('button', { name: 'Remove key' }).click()

		await expect.element(page.getByText('vault sealed')).toBeVisible()
		// The dialog closes so the error is not trapped behind its overlay.
		await expect
			.element(page.getByText(/takes effect immediately/))
			.not.toBeInTheDocument()
		await expect
			.element(page.getByLabelText('API key', { exact: true }))
			.toHaveAttribute('placeholder', 'Stored — leave blank to keep')
		expect(invalidate).not.toHaveBeenCalled()
	})

	it('canceling key removal makes no request', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByRole('button', { name: 'Remove stored API key' }).click()
		await page.getByRole('button', { name: 'Cancel' }).click()

		await expect
			.element(page.getByText(/takes effect immediately/))
			.not.toBeInTheDocument()
		expect(deleteMemoryApiKey).not.toHaveBeenCalled()
	})

	it('seeds the draft from the load snapshot', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })
		await expect
			.element(page.getByRole('radio', { name: 'External HTTP' }))
			.toBeChecked()
		await expect
			.element(page.getByLabelText('Base URL'))
			.toHaveValue('https://hindsight.example.com')

		cleanup()
		render(TestMemoryPage, { data: createData({ config: LOCAL_PROVISIONED }) })
		await expect
			.element(page.getByRole('radio', { name: 'Local runtime' }))
			.toBeChecked()
		await expect
			.element(page.getByLabelText('Runtime path'))
			.toHaveValue('/var/lib/ava/hindsight')
		await expect.element(page.getByRole('checkbox')).toBeChecked()
	})

	it('resets the draft from the refetched snapshot after a save', async () => {
		const view = render(TestMemoryPage, {
			data: createData({ config: EXTERNAL })
		})
		vi.mocked(invalidate).mockImplementation(async () => {
			await view.rerender({
				data: createData({
					config: {
						...EXTERNAL,
						external: {
							...EXTERNAL.external,
							baseUrl: 'https://saved.example.com'
						}
					}
				})
			})
		})
		await page.getByLabelText('Base URL').fill('https://draft.example.com ')
		await page.getByLabelText('API key', { exact: true }).fill('secret')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() =>
			expect(invalidate).toHaveBeenCalledWith('memory:config')
		)
		await expect
			.element(page.getByLabelText('Base URL'))
			.toHaveValue('https://saved.example.com')
		await expect
			.element(page.getByLabelText('API key', { exact: true }))
			.toHaveValue('')
		await expect.element(page.getByText('Saved.')).toBeVisible()
	})

	it('clears the saved banner on the next draft edit', async () => {
		const view = render(TestMemoryPage, {
			data: createData({ config: EXTERNAL })
		})
		vi.mocked(invalidate).mockImplementation(async () => {
			await view.rerender({ data: createData({ config: EXTERNAL }) })
		})
		await page.getByRole('button', { name: 'Save' }).click()
		await expect.element(page.getByText('Saved.')).toBeVisible()

		await page.getByLabelText('Base URL').fill('https://next.example.com')
		await expect.element(page.getByText('Saved.')).not.toBeInTheDocument()
	})

	it('keeps the draft when data is replaced without a memory:config refetch', async () => {
		const view = render(TestMemoryPage, {
			data: createData({ config: EXTERNAL })
		})
		await page.getByLabelText('Base URL').fill('https://draft.example.com')

		// An ancestor load re-ran: SvelteKit hands the page a new data object
		// whose page-level fields are unchanged.
		await view.rerender({ data: createData({ config: EXTERNAL }) })

		await expect
			.element(page.getByLabelText('Base URL'))
			.toHaveValue('https://draft.example.com')
		expect(invalidate).not.toHaveBeenCalled()
	})

	it('replaces the form when the refetch fails after a save', async () => {
		const view = render(TestMemoryPage, {
			data: createData({ config: EXTERNAL })
		})
		vi.mocked(invalidate).mockImplementation(async () => {
			await view.rerender({
				data: createData({
					config: null,
					error: 'Failed to load memory configuration'
				})
			})
		})
		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(page.getByText('Failed to load memory configuration'))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Save' }))
			.not.toBeInTheDocument()
	})

	it('never sends the fields of the mode that is not selected', async () => {
		render(TestMemoryPage, { data: createData({ config: EXTERNAL }) })

		await page.getByLabelText('API key', { exact: true }).fill('secret')
		await page.getByText('Off', { exact: true }).click()
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => expect(saveMemory).toHaveBeenCalled())
		expect(vi.mocked(saveMemory).mock.calls[0][0]).toEqual({
			mode: 'off',
			external: { baseUrl: '', apiKey: '' },
			local: { runtimePath: '', installIfMissing: false }
		})
	})
})
