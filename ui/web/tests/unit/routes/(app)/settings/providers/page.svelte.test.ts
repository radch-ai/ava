import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import * as providersService from '#lib/services/providers'
import type { Provider } from '#lib/types/provider'
import ProvidersPage from '#routes/settings/providers/+page.svelte'
import ProviderForm from '#routes/settings/providers/ProviderForm.svelte'
import { invalidateAll } from '$app/navigation'

// Mock the provider catalog service — the page never hits the network.
vi.mock('#lib/services/providers', () => ({
	getProviders: vi.fn(),
	getModels: vi.fn(async () => ({ groups: [] })),
	getModelsByProvider: vi.fn(async () => ({
		systemModels: [],
		source: 'none'
	})),
	createProvider: vi.fn(),
	updateProvider: vi.fn(),
	deleteProvider: vi.fn()
}))

// Mock SvelteKit navigation: the page invalidates after every mutation.
vi.mock('$app/navigation', () => ({
	invalidateAll: vi.fn()
}))

vi.mock('$app/paths', () => ({
	resolve: vi.fn((path: string, params?: Record<string, string>) => {
		const result = path.replace(/^\/?\([^)]*\)\//, '/')
		return params?.agentId
			? result.replace('[agentId]', params.agentId)
			: result
	})
}))

const openai: Provider = {
	id: 'provider-1',
	name: 'OpenAI',
	baseUrl: 'https://api.openai.com/v1',
	protocol: 'openai-responses',
	hasKey: true,
	models: [{ id: 'openai/gpt-4' }, { id: 'openai/gpt-4o' }]
}

const mistral: Provider = {
	id: 'provider-2',
	name: 'Mistral',
	baseUrl: 'https://api.mistral.ai/v1',
	protocol: 'openai-responses',
	hasKey: false,
	models: []
}

// A provider with one declared window: the window rides its row, so
// renaming the id keeps the value.
const declared: Provider = {
	...openai,
	models: [
		{ id: 'openai/gpt-4', contextWindow: 128000 },
		{ id: 'openai/gpt-4o' }
	]
}

// The row the server returns for a create made with the blank form.
const created: Provider = {
	id: 'provider-3',
	name: 'Fresh',
	baseUrl: 'https://api.fresh.test/v1',
	protocol: 'openai-responses',
	hasKey: false,
	models: []
}

function renderPage(providers: Provider[]) {
	return render(ProvidersPage, {
		data: { agents: [], agentsError: null, providers, providersError: null }
	})
}

describe('Providers & Models page', () => {
	beforeEach(() => {
		vi.clearAllMocks()
		vi.mocked(providersService.getProviders).mockResolvedValue({
			providers: []
		})
		vi.mocked(providersService.getModelsByProvider).mockResolvedValue({
			systemModels: [],
			source: 'none'
		})
	})

	afterEach(() => {
		cleanup()
	})

	it('lists providers with base URL, key state and model ids', async () => {
		renderPage([openai, mistral])

		await expect
			.element(page.getByRole('heading', { name: 'OpenAI' }))
			.toBeVisible()
		await expect
			.element(page.getByText('https://api.openai.com/v1', { exact: true }))
			.toBeVisible()
		// The stored key never leaves the API; the row says whether one is set.
		await expect.element(page.getByText('Key set')).toBeVisible()
		await expect.element(page.getByText('No key')).toBeVisible()
		// Empty custom list is not a broken provider — system models
		// still serve the selector.
		await expect
			.element(
				page.getByText('No custom models — system models still selectable.')
			)
			.toBeVisible()
		await expect
			.element(page.getByText('openai/gpt-4o', { exact: true }))
			.toBeVisible()
		await expect
			.element(page.getByText('openai/gpt-4', { exact: true }))
			.toBeVisible()
	})

	it('opens the blank form on Add New API / Models and returns on Cancel', async () => {
		renderPage([])

		await page.getByRole('button', { name: 'Add provider' }).click()
		// A new provider has no models until saved — the form says so.
		await expect
			.element(
				page.getByText('Save the provider first, then add custom models.')
			)
			.toBeVisible()
		// System models need a saved provider to fetch — no stuck
		// "Loading…" in add mode.
		await expect
			.element(page.getByText('Listed once the provider is saved.'))
			.toBeVisible()
		await expect.element(page.getByText('Loading…')).not.toBeInTheDocument()

		await page.getByRole('button', { name: 'Cancel' }).click()
		await expect
			.element(page.getByPlaceholder('OpenRouter'))
			.not.toBeInTheDocument()
	})

	it('sends the selected protocol when creating a provider', async () => {
		vi.mocked(providersService.createProvider).mockResolvedValue({
			id: 'provider-3'
		})
		renderPage([])

		await page.getByRole('button', { name: 'Add provider' }).click()
		// Defaults to the Responses protocol.
		const protocol = page.getByLabelText('Protocol')
		await expect
			.element(protocol)
			.toHaveTextContent('OpenAI Responses')
		await protocol.click()
		await page
			.getByRole('option', { name: 'Anthropic-compatible (Messages)' })
			.click()
		await page.getByLabelText('Name').fill('Claude')
		await page.getByLabelText('Base URL').fill('https://api.anthropic.com/v1')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.createProvider).toHaveBeenCalledWith({
				name: 'Claude',
				baseUrl: 'https://api.anthropic.com/v1',
				apiKey: '',
				protocol: 'anthropic'
			})
		})
	})

	it('sends a changed protocol on edit', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(openai)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		const protocol = page.getByLabelText('Protocol')
		await expect
			.element(protocol)
			.toHaveTextContent('OpenAI Responses')
		await protocol.click()
		await page
			.getByRole('option', { name: 'Anthropic-compatible (Messages)' })
			.click()
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-1',
				expect.objectContaining({ protocol: 'anthropic' })
			)
		})
	})

	it('preselects the saved protocol and keeps it out of an unchanged patch', async () => {
		const claude: Provider = {
			...openai,
			id: 'provider-9',
			name: 'Claude',
			baseUrl: 'https://api.anthropic.com/v1',
			protocol: 'anthropic'
		}
		vi.mocked(providersService.updateProvider).mockResolvedValue(claude)
		renderPage([claude])

		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(page.getByLabelText('Protocol'))
			.toHaveTextContent('Anthropic-compatible (Messages)')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalled()
		})
		const patch = vi.mocked(providersService.updateProvider).mock.calls[0][1]
		expect(patch).not.toHaveProperty('protocol')
	})

	it('saves an edited provider with declared entries and no key when blank', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(openai)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(page.getByLabelText('Base URL'))
			.toHaveValue('https://api.openai.com/v1')
		// One box per model, prefilled with its id.
		await expect
			.element(page.getByLabelText('Model').first())
			.toHaveValue('openai/gpt-4')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-1',
				{
					name: 'OpenAI',
					baseUrl: 'https://api.openai.com/v1',
					apiKey: undefined,
					models: [{ id: 'openai/gpt-4' }, { id: 'openai/gpt-4o' }]
				}
			)
		})
	})

	it('keeps a declared window on its row across an id edit', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(declared)
		renderPage([declared])

		await page.getByRole('button', { name: 'Edit' }).click()
		// Renaming the id keeps the row's window: the window is the
		// entry's own field, sent beside the id.
		await page.getByLabelText('Model').first().fill('openai/gpt-4.1')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-1',
				{
					name: 'OpenAI',
					baseUrl: 'https://api.openai.com/v1',
					apiKey: undefined,
					models: [
						{ id: 'openai/gpt-4.1', contextWindow: 128000, isNew: true },
						{ id: 'openai/gpt-4o' }
					]
				}
			)
		})
	})

	it('marks an added model as new', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(openai)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByRole('button', { name: 'Add model' }).click()
		await page
			.getByLabelText('Model', { exact: true })
			.last()
			.fill('openai/gpt-5')
		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-1',
				expect.objectContaining({
					models: [
						{ id: 'openai/gpt-4' },
						{ id: 'openai/gpt-4o' },
						{ id: 'openai/gpt-5', isNew: true }
					]
				})
			)
		})
	})

	it('deletes only after the confirm click', async () => {
		vi.mocked(providersService.deleteProvider).mockResolvedValue(undefined)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByRole('button', { name: 'Delete' }).click()
		// Armed: the row asks before wiping the provider and its models.
		await expect
			.element(page.getByRole('button', { name: 'Delete provider?' }))
			.toBeVisible()
		expect(providersService.deleteProvider).not.toHaveBeenCalled()

		await page.getByRole('button', { name: 'Delete provider?' }).click()
		expect(providersService.deleteProvider).toHaveBeenCalledWith('provider-1')
	})

	it('surfaces the service error when saving fails', async () => {
		vi.mocked(providersService.updateProvider).mockRejectedValue(
			new Error('Model "openai/gpt-4" already belongs to another provider')
		)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(
				page.getByText(
					'Model "openai/gpt-4" already belongs to another provider'
				)
			)
			.toBeVisible()
	})

	it('labels the list by its source', async () => {
		const getModels = vi.mocked(providersService.getModelsByProvider)
		getModels.mockResolvedValueOnce({
			systemModels: ['live-1'],
			source: 'live'
		})
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(page.getByRole('heading', { name: 'Endpoint models' }))
			.toBeVisible()
		await expect
			.element(page.getByText('live-1', { exact: true }))
			.toBeVisible()

		cleanup()
		getModels.mockResolvedValueOnce({
			systemModels: ['cat-1'],
			source: 'catalog'
		})
		renderPage([openai])
		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(page.getByRole('heading', { name: 'Catalog models' }))
			.toBeVisible()
		await expect.element(page.getByText('cat-1', { exact: true })).toBeVisible()
	})

	it('warns above the custom models when nothing lists models', async () => {
		vi.mocked(providersService.getModelsByProvider).mockResolvedValue({
			systemModels: [],
			source: 'none'
		})
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(
				page.getByText(
					'No models found via the endpoint or the catalog — add custom models to use this provider.'
				)
			)
			.toBeVisible()
		await expect
			.element(page.getByRole('heading', { name: 'Endpoint models' }))
			.not.toBeInTheDocument()
		await expect.element(page.getByText('None found')).not.toBeInTheDocument()
	})

	it('keeps the form open after a save that verified nothing', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(mistral)
		renderPage([mistral])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByLabelText('API key').fill('k-9')
		await page.getByRole('button', { name: 'Save' }).click()

		await expect
			.element(page.getByText('Provider configuration saved.'))
			.toBeVisible()
		await expect.element(page.getByLabelText('Name')).toBeVisible()
		await expect.element(page.getByLabelText('API key')).toHaveValue('')
		await vi.waitFor(() => {
			expect(invalidateAll).toHaveBeenCalled()
		})
	})

	it('closes the form after a save with models', async () => {
		vi.mocked(providersService.getModelsByProvider).mockResolvedValue({
			systemModels: ['live-1'],
			source: 'live'
		})
		vi.mocked(providersService.updateProvider).mockResolvedValue(openai)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByRole('button', { name: 'Save' }).click()

		await expect.element(page.getByLabelText('Name')).not.toBeInTheDocument()
	})

	it('closes the form when only custom models exist', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(openai)
		renderPage([openai])

		await page.getByRole('button', { name: 'Edit' }).click()
		await page.getByRole('button', { name: 'Save' }).click()

		await expect.element(page.getByLabelText('Name')).not.toBeInTheDocument()
	})

	it('opens the created row with the saved line', async () => {
		await createFresh()
		await expect
			.element(page.getByText('Provider configuration saved.'))
			.toBeVisible()
		await expect
			.element(
				page.getByText(
					'No models found via the endpoint or the catalog — add custom models to use this provider.'
				)
			)
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Add model' }))
			.toBeVisible()
		await vi.waitFor(() => {
			expect(providersService.getModelsByProvider).toHaveBeenCalledWith(
				'provider-3'
			)
		})
	})

	it('patches the created provider on the next save and never creates twice', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(created)
		await createFresh()
		await page.getByRole('button', { name: 'Add model' }).click()
		await page
			.getByLabelText('Model', { exact: true })
			.last()
			.fill('fresh/model-1')
		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-3',
				expect.objectContaining({
					models: [{ id: 'fresh/model-1', isNew: true }]
				})
			)
		})
		expect(providersService.createProvider).toHaveBeenCalledTimes(1)
	})

	it('carries a protocol change on the second save', async () => {
		vi.mocked(providersService.updateProvider).mockResolvedValue(created)
		await createFresh()
		const protocol = page.getByLabelText('Protocol')
		await protocol.click()
		await page
			.getByRole('option', { name: 'Anthropic-compatible (Messages)' })
			.click()
		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => {
			expect(providersService.updateProvider).toHaveBeenCalledWith(
				'provider-3',
				expect.objectContaining({ protocol: 'anthropic' })
			)
		})
	})

	it('clears the saved line when the row is reopened', async () => {
		await createFresh()
		await page.getByRole('button', { name: 'Cancel' }).click()
		await page.getByRole('button', { name: 'Edit' }).click()
		await expect
			.element(page.getByText('Provider configuration saved.'))
			.not.toBeInTheDocument()
	})

	// Creates a provider through the blank form and hands the page the
	// row the server returns, as a reload would after invalidateAll.
	async function createFresh(): Promise<void> {
		vi.mocked(providersService.createProvider).mockResolvedValue({
			id: 'provider-3'
		})
		const { rerender } = renderPage([])

		await page.getByRole('button', { name: 'Add provider' }).click()
		await page.getByLabelText('Name').fill('Fresh')
		await page.getByLabelText('Base URL').fill('https://api.fresh.test/v1')
		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => {
			expect(invalidateAll).toHaveBeenCalled()
		})
		await rerender({
			data: {
				agents: [],
				agentsError: null,
				providers: [created],
				providersError: null
			}
		})
	}
})

describe('ProviderForm', () => {
	const noop = () => {}

	it('shows the saved line when the parent says the provider was just saved', async () => {
		render(ProviderForm, {
			provider: mistral,
			saved: true,
			onsaved: noop,
			oncancel: noop
		})
		await expect
			.element(page.getByText('Provider configuration saved.'))
			.toBeVisible()
		await expect
			.element(page.getByRole('button', { name: 'Add model' }))
			.toBeVisible()
	})

	it('hides the saved line until a save verifies nothing', async () => {
		render(ProviderForm, { provider: mistral, onsaved: noop, oncancel: noop })
		await expect
			.element(page.getByText('Provider configuration saved.'))
			.not.toBeInTheDocument()
	})

	it('reports the id when an edit verified nothing', async () => {
		const onsaved = vi.fn()
		vi.mocked(providersService.updateProvider).mockResolvedValue(mistral)
		render(ProviderForm, { provider: mistral, onsaved, oncancel: noop })
		await page.getByLabelText('Name').fill('Renamed')
		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => {
			expect(onsaved).toHaveBeenCalledWith(true, 'provider-2')
		})
		await expect
			.element(page.getByText('Provider configuration saved.'))
			.toBeVisible()
	})
})
