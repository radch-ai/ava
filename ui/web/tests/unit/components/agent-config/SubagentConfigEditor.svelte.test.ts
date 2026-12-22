import { afterEach, describe, expect, it, vi } from 'vitest'
import { page } from 'vitest/browser'
import { cleanup, render } from 'vitest-browser-svelte'
import { SubagentConfigEditor } from '#components/agent-config'
import { modelsStore } from '#lib/models'
import type { SubagentConfig, SubagentIdentity } from '#lib/types/agent'

// The Model panel asks the shared catalog store for its list.
vi.mock('#lib/services/providers', () => ({
	getModels: vi.fn(async () => ({
		groups: [
			{
				providerName: 'OpenAI',
				models: [{ id: 'gpt-4', providerId: 'p-openai' }]
			}
		]
	}))
}))

type EditableSubagentConfig = SubagentConfig &
	Pick<SubagentIdentity, 'name' | 'icon'>

function createConfig(
	overrides: Partial<EditableSubagentConfig> = {}
): EditableSubagentConfig {
	return {
		name: 'Librarian',
		icon: 'globe',
		callingAgentDescription: 'Finds sources and returns cited findings.',
		soul: { personality: 'Patient', identity: 'Research worker' },
		operatingInstructions: 'Cite sources',
		toolsContext: '',
		model: null,
		...overrides
	}
}

function renderEditor(configuration = createConfig()) {
	const onSave = vi.fn()
	const onCancel = vi.fn()
	render(SubagentConfigEditor, { configuration, onSave, onCancel })
	return { onSave, onCancel }
}

async function openCallerPanel() {
	await page.getByRole('button', { name: /calling agents/i }).click()
}

// The label wraps across lines in the DOM; match the stable prefix.
const inheritLabel = /use the calling agent's model/i

afterEach(() => {
	cleanup()
	// The catalog store is session-wide; each test starts unloaded.
	modelsStore.loaded = false
	modelsStore.groups = []
	modelsStore.error = null
})

describe('SubagentConfigEditor', () => {
	it('shows the stored inheritance as a checked box and a disabled picker', async () => {
		renderEditor()
		await openCallerPanel()

		await expect.element(page.getByLabelText(inheritLabel)).toBeChecked()
		await expect.element(page.getByRole('combobox')).toBeDisabled()
	})

	it('shows an explicit override as unchecked with an enabled picker', async () => {
		renderEditor(
			createConfig({ model: { id: 'gpt-4', providerId: 'p-openai' } })
		)
		await openCallerPanel()

		await expect.element(page.getByLabelText(inheritLabel)).not.toBeChecked()
		await expect.element(page.getByRole('combobox')).toBeEnabled()
	})

	it('checking clears the draft and saves null', async () => {
		const { onSave } = renderEditor(
			createConfig({ model: { id: 'gpt-4', providerId: 'p-openai' } })
		)
		await openCallerPanel()

		await page.getByLabelText(inheritLabel).click()
		await expect.element(page.getByLabelText(inheritLabel)).toBeChecked()
		await expect.element(page.getByRole('combobox')).toBeDisabled()

		await page.getByRole('button', { name: 'Save' }).click()
		await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
		expect(onSave.mock.calls[0][0].model).toBeNull()
	})

	it('shows one Calling agents entry and marks it when the model changes', async () => {
		renderEditor()
		// The model override lives inside the caller panel, not in its own entry.
		expect(page.getByRole('button', { name: /^model$/i }).query()).toBeNull()
		await openCallerPanel()

		await page.getByLabelText(inheritLabel).click()

		await expect
			.element(page.getByRole('button', { name: /calling agents/i }))
			.toHaveTextContent(/\*/)
	})

	it('unchecking does not restore an old selection and blocks Save until one is chosen', async () => {
		const { onSave } = renderEditor()
		await openCallerPanel()

		await page.getByLabelText(inheritLabel).click()
		await expect.element(page.getByLabelText(inheritLabel)).not.toBeChecked()
		await expect.element(page.getByRole('combobox')).toBeEnabled()

		await page.getByRole('button', { name: 'Save' }).click()
		expect(onSave).not.toHaveBeenCalled()
		await expect
			.element(page.getByText(/select a model, or use the calling agent/i))
			.toBeVisible()
	})

	it('saves an explicitly selected model', async () => {
		const { onSave } = renderEditor()
		await openCallerPanel()

		await page.getByLabelText(inheritLabel).click()
		await expect.element(page.getByRole('combobox')).toBeEnabled()
		await page.getByRole('combobox').click()
		const option = page.getByRole('option', { name: 'gpt-4' })
		await expect.element(option).toBeVisible()
		await option.click()

		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
		expect(onSave.mock.calls[0][0].model).toEqual({
			id: 'gpt-4',
			providerId: 'p-openai'
		})
	})

	it('blocks Save when "When to call this subagent" is blank', async () => {
		const { onSave } = renderEditor(
			createConfig({ callingAgentDescription: '   ' })
		)

		await page.getByRole('button', { name: 'Save' }).click()

		expect(onSave).not.toHaveBeenCalled()
		await expect
			.element(page.getByText('Describe when agents should call this subagent'))
			.toBeVisible()
	})

	it('blocks Save when "When to call this subagent" contains newlines or control characters', async () => {
		const { onSave } = renderEditor(
			createConfig({ callingAgentDescription: 'first line\nsecond line' })
		)

		await page.getByRole('button', { name: 'Save' }).click()

		expect(onSave).not.toHaveBeenCalled()
		await expect
			.element(
				page.getByText(
					'Calling agent description cannot contain control or invisible characters'
				)
			)
			.toBeVisible()
	})

	it('saves a valid configuration with the calling-agent description and inherited model', async () => {
		const { onSave } = renderEditor()

		await page.getByRole('button', { name: 'Save' }).click()

		await vi.waitFor(() => expect(onSave).toHaveBeenCalledTimes(1))
		expect(onSave.mock.calls[0][0]).toMatchObject({
			callingAgentDescription: 'Finds sources and returns cited findings.',
			model: null
		})
	})
})
