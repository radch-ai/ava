<script lang="ts" generics="C extends AnyAgentConfig">
	import { type Snippet, untrack } from 'svelte'
	import { SvelteSet } from 'svelte/reactivity'
	import type { AgentIconName } from '#components/agent-icons/index.ts'
	import { Button } from '#components/ui/button'
	import { Input } from '#components/ui/input'
	import UnsavedChangesDialog from '#components/unsaved-changes/UnsavedChangesDialog.svelte'
	import { SUPERAGENT_AGENT_ID } from '#lib/config'
	import {
		// biome-ignore lint/correctness/noUnusedImports: used in the generics attribute of this script tag
		type AnyAgentConfig,
		type ConfigFieldName,
		cloneConfiguration,
		FIELD_CONFIGS,
		getChangedFields
	} from '#lib/types/agent'
	import AgentIconPicker from './AgentIconPicker.svelte'
	import ConfigTextField from './ConfigTextField.svelte'
	import SoulEditor from './SoulEditor.svelte'
	import ToolsEditor from './ToolsEditor.svelte'

	interface Props {
		/** The agent whose config is edited; undefined on the creation pages */
		agentId?: string
		/** Render the tool-list panel for toolsContext; off for
		 * compositions that store only the tools text (subagents). */
		toolsEditor?: boolean
		configuration: C
		/** Field list this composition renders */
		fields: readonly ConfigFieldName[]
		/** Hint for the name input */
		namePlaceholder?: string
		/** Called when save is clicked with the configuration */
		onSave: (config: C) => void | Promise<void>
		/** Called when cancel is confirmed (no changes or user discarded) */
		onCancel: () => void
		/** Label for the save button */
		saveLabel?: string
		/** Label for the cancel button */
		cancelLabel?: string
		/** Helper text shown above buttons */
		helperText?: string
		/** Bindable flag for tracking changes */
		hasChanges?: boolean
		/** Panels owned by the composing configuration (user context,
		 * heartbeat, cron jobs); rendered for their field ids. */
		extraPanel?: Snippet<[ConfigFieldName, C]>
	}

	let {
		agentId,
		toolsEditor = true,
		configuration,
		fields,
		namePlaceholder = FIELD_CONFIGS.name.placeholder,
		onSave,
		onCancel,
		saveLabel = 'Save',
		cancelLabel = 'Cancel',
		helperText = 'Please review and edit the options above, then click Save to apply your changes.',
		// bindable prop synced to parent via $effect
		hasChanges = $bindable(false),
		extraPanel
	}: Props = $props()

	// Nav shows one entry per panel; icon is tracked as a field but its picker
	// lives in the Name panel, so it gets no sidebar entry of its own.
	const navFields = $derived(fields.filter((field) => field !== 'icon'))

	// The seeded system agent's name and icon are fixed by schema
	// triggers; the editor never offers a change the database rejects.
	const identityLocked = $derived(agentId === SUPERAGENT_AGENT_ID)

	// Local working copy of configuration, cloned once at creation. Consumers
	// that switch the underlying record remount the editor against the new
	// baseline instead of resetting the user's edits.
	let localConfiguration = $state<C>(
		untrack(() => cloneConfiguration(configuration))
	)

	// Track which specific fields have unsaved changes
	let dirtyFields = $derived(
		new SvelteSet(getChangedFields(localConfiguration, configuration, fields))
	)

	// Anything unsaved? Derived from the dirty set so guards, markers and
	// save patches can never disagree
	const hasLocalChanges = $derived(dirtyFields.size > 0)

	// Sync to bindable prop
	$effect(() => {
		hasChanges = hasLocalChanges
	})

	// Currently selected field
	let selectedField = $state<ConfigFieldName>(untrack(() => fields[0]))

	// Confirmation dialog state
	let showConfirmDialog = $state(false)

	// Save failures from the parent's onSave reject through; shown once
	// here for every consumer
	let saveError = $state<string | null>(null)

	async function handleSave() {
		saveError = null
		try {
			await onSave(localConfiguration)
		} catch (error) {
			// Parents let save failures reject through — the editor owns
			// displaying them (same banner for every consumer)
			saveError = error instanceof Error ? error.message : 'Failed to save'
		}
	}

	function handleCancel() {
		if (hasLocalChanges) {
			showConfirmDialog = true
		} else {
			onCancel()
		}
	}

	function handleKeepEditing() {
		showConfirmDialog = false
	}

	function handleDiscardChanges() {
		showConfirmDialog = false
		onCancel()
	}
</script>

<div class="flex min-h-0 flex-1 flex-col">
	<!-- Top section: Field list + Content area (flex-1 to take remaining space) -->
	<div class="flex flex-1 overflow-hidden border-t">
		<!-- Left panel: Field list -->
		<div class="w-48 border-r py-2">
			{#each navFields as field (field)}
				<button
					type="button"
					class="w-full px-4 py-2.5 text-left text-sm transition-colors {selectedField ===
					field
						? 'active-field'
						: 'hover-field'}"
					onclick={() => (selectedField = field)}
				>
					<span class="flex items-center gap-1">
						{FIELD_CONFIGS[field]?.label ?? field}
						{#if dirtyFields.has(field) ||
							(field === 'name' && dirtyFields.has('icon'))}
							<span class="text-primary">*</span>
						{/if}
					</span>
				</button>
			{/each}
		</div>

		<!-- Right panel: Content area -->
		<div class="bg-background flex-1 overflow-y-auto p-4">
			{#if selectedField === 'name'}
				{@const config = localConfiguration}
				<div class="flex flex-col gap-4">
					<div>
						<label for="agent-name" class="mb-2 block text-sm font-medium">
							{FIELD_CONFIGS.name.label}
						</label>
						<Input
							id="agent-name"
							value={config.name}
							oninput={(e) => (config.name = e.currentTarget.value)}
							placeholder={namePlaceholder}
							disabled={identityLocked}
						/>
						{#if identityLocked}
							<p class="text-muted-foreground mt-2 text-xs">
								System agent — name and icon are fixed.
							</p>
						{/if}
					</div>
					<div>
						<label for="agent-icon" class="mb-2 block text-sm font-medium">
							{FIELD_CONFIGS.icon.label}
						</label>
						<AgentIconPicker
							id="agent-icon"
							value={config.icon as AgentIconName}
							onselect={(icon) => (config.icon = icon)}
							disabled={identityLocked}
						/>
					</div>
				</div>
			{:else if selectedField === 'soul'}
				<SoulEditor bind:soul={localConfiguration.soul} />
			{:else if selectedField === 'operatingInstructions'}
				<ConfigTextField
					value={localConfiguration.operatingInstructions}
					config={FIELD_CONFIGS.operatingInstructions}
					onchange={(v) => {
						localConfiguration.operatingInstructions = v
					}}
				/>
			{:else if selectedField === 'toolsContext'}
				{#if toolsEditor}
					<ToolsEditor
						{agentId}
						value={localConfiguration.toolsContext}
						onchange={(v) => {
							localConfiguration.toolsContext = v
						}}
					/>
				{:else}
					<ConfigTextField
						value={localConfiguration.toolsContext}
						config={FIELD_CONFIGS.toolsContext}
						onchange={(v) => {
							localConfiguration.toolsContext = v
						}}
					/>
				{/if}
			{:else if extraPanel}
				{@render extraPanel(selectedField, localConfiguration)}
			{/if}
		</div>
	</div>
	<!-- Action buttons at bottom -->
	<div
		class="border-border/50 mr-1 mb-2 flex flex-col items-end gap-6 border-t"
	>
		<p class="text-muted-foreground text-xs">
			{helperText}
		</p>
		{#if saveError}
			<p
				role="alert"
				class="bg-destructive/10 text-destructive rounded-lg p-3 text-center text-sm"
			>
				{saveError}
			</p>
		{/if}
		<div class="flex gap-4">
			<Button size="lg" class="sm:min-w-36" onclick={handleSave}
				>{saveLabel}</Button
			>
			<Button
				variant="outline"
				size="lg"
				class="sm:min-w-36"
				onclick={handleCancel}
			>
				{cancelLabel}
			</Button>
		</div>
	</div>
</div>

<!-- Confirmation dialog for unsaved changes -->
<UnsavedChangesDialog
	bind:open={showConfirmDialog}
	onDiscard={handleDiscardChanges}
	onKeepEditing={handleKeepEditing}
/>

<style>
	.active-field {
		background-color: var(--sidebar-active);
		color: var(--sidebar-active-foreground);
	}

	.hover-field:hover {
		background-color: var(--sidebar-accent);
		color: var(--sidebar-accent-foreground);
	}
</style>
