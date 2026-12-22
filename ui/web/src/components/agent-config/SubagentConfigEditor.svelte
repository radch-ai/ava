<script lang="ts">
	import ModelSelector from '#components/ModelSelector.svelte'
	import { Textarea } from '#components/ui/textarea'
	import type { ModelEntry } from '#lib/models'
	import {
		getSubagentTools,
		toggleSubagentMcp,
		toggleSubagentTool
	} from '#lib/services/subagent'
	import {
		type ConfigFieldName,
		FIELD_CONFIGS,
		SUBAGENT_FIELDS,
		type SubagentConfig,
		type SubagentIdentity
	} from '#lib/types/agent'
	import type { ToolOwnerOperations } from '#lib/types/tool'
	import ConfigEditor from './ConfigEditor.svelte'

	// The subagent configuration composition: identity, the caller-facing
	// panel (when agents use it, what model runs it), and the child-facing
	// prompt texts.
	type EditableSubagentConfig = SubagentConfig &
		Pick<SubagentIdentity, 'name' | 'icon'>

	// "Calling agents" is one panel over two stored fields: the model
	// override is a companion of the calling-agent description: no nav
	// entry of its own, and its changes mark that panel instead.
	const CALLER_PANEL: Partial<
		Record<ConfigFieldName, readonly ConfigFieldName[]>
	> = { callingAgentDescription: ['model'] }

	// Stable for this editor: an inline/reactive object would retrigger
	// the Tools panel's fetch effect on every update.
	const TOOL_OPERATIONS: ToolOwnerOperations = {
		getTools: getSubagentTools,
		toggleTool: toggleSubagentTool,
		toggleMcp: toggleSubagentMcp
	}

	interface Props {
		/** The subagent whose config is edited; undefined on the creation page */
		subagentId?: string
		configuration: EditableSubagentConfig
		onSave: (config: EditableSubagentConfig) => void | Promise<void>
		onCancel: () => void
		saveLabel?: string
		cancelLabel?: string
		helperText?: string
		namePlaceholder?: string
		/** Bindable flag for tracking changes */
		hasChanges?: boolean
	}

	let {
		subagentId,
		configuration,
		onSave,
		onCancel,
		saveLabel = 'Save',
		cancelLabel = 'Cancel',
		helperText = 'Please review and edit the options above, then click Save to apply your changes.',
		namePlaceholder = 'Enter subagent name...',
		hasChanges = $bindable(false)
	}: Props = $props()

	// The unchecked-but-unselected model draft: not null (that is caller
	// inheritance), and not a usable selection either. It is an ordinary
	// invalid form state, so the shared dirty/save flow needs no special
	// case.
	function emptyModel(): ModelEntry {
		return { id: '', providerId: '' }
	}

	async function handleSave(config: EditableSubagentConfig) {
		const description = config.callingAgentDescription ?? ''
		if (!description.trim()) {
			throw new Error('Describe when agents should call this subagent')
		}
		if (/[\p{Cc}\p{Cf}\p{Zl}\p{Zp}]/u.test(description)) {
			throw new Error(
				'Calling agent description cannot contain control or invisible characters'
			)
		}
		if (config.model !== null) {
			if (!config.model.id || !config.model.providerId) {
				throw new Error('Select a model, or use the calling agent’s model')
			}
		}
		await onSave(config)
	}
</script>

<ConfigEditor
	ownerId={subagentId}
	ownerNoun="subagent"
	toolOperations={TOOL_OPERATIONS}
	{configuration}
	fields={SUBAGENT_FIELDS}
	companions={CALLER_PANEL}
	{namePlaceholder}
	onSave={handleSave}
	{onCancel}
	{saveLabel}
	{cancelLabel}
	{helperText}
	bind:hasChanges
>
	{#snippet extraPanel(field, config)}
		{#if field === 'callingAgentDescription'}
			{@const inheritsCallerModel = config.model === null}
			<div class="flex flex-col gap-6">
				<p class="text-muted-foreground text-sm">
					{FIELD_CONFIGS.callingAgentDescription.description}
				</p>
				<div class="space-y-2">
					<label for="subagent-when-to-use" class="block text-sm font-medium">
						When to call this subagent
					</label>
					<p class="text-muted-foreground text-sm">
						Agents read this and invoke the subagent based on it. Describe what
						it does and when it's the right choice.
					</p>
					<Textarea
						id="subagent-when-to-use"
						value={config.callingAgentDescription ?? ''}
						placeholder={FIELD_CONFIGS.callingAgentDescription.placeholder}
						oninput={(e) => {
							config.callingAgentDescription = e.currentTarget.value
						}}
						class="min-h-24"
					/>
				</div>
				<div class="space-y-2">
					<label for="subagent-model" class="block text-sm font-medium"
						>Model</label
					>
					<p class="text-muted-foreground text-sm">
						Choose a different model for this subagent's work.
					</p>
					<ModelSelector
						id="subagent-model"
						showDefault={false}
						disabled={inheritsCallerModel}
						nullLabel="Select model"
						value={config.model ?? null}
						onChange={(selection) => {
							config.model = selection
						}}
					/>
					<label
						for="subagent-use-caller-model"
						class="flex items-start gap-2 text-sm"
					>
						<input
							id="subagent-use-caller-model"
							type="checkbox"
							class="mt-0.5"
							checked={inheritsCallerModel}
							onchange={(e) => {
								config.model = e.currentTarget.checked ? null : emptyModel()
							}}
						>
						<span>
							Use the calling agent's model instead of configuring a different
							model for this subagent.
						</span>
					</label>
				</div>
			</div>
		{/if}
	{/snippet}
</ConfigEditor>
