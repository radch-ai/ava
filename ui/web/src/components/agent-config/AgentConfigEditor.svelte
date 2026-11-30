<script lang="ts">
	import {
		AGENT_FIELDS,
		type AgentConfig,
		type AgentIdentity,
		type ConfigFieldName,
		FIELD_CONFIGS
	} from '#lib/types/agent'
	import ConfigEditor from './ConfigEditor.svelte'
	import ConfigTextField from './ConfigTextField.svelte'
	import CronJobEditor from './CronJobEditor.svelte'
	import HeartbeatEditor from './HeartbeatEditor.svelte'

	// The agent configuration composition: identity plus every agent field.
	type EditableAgentConfig = AgentConfig & Pick<AgentIdentity, 'name' | 'icon'>

	interface Props {
		/** The agent whose config is edited; undefined on the creation pages */
		agentId?: string
		configuration: EditableAgentConfig
		/** Called when save is clicked with the configuration */
		onSave: (config: EditableAgentConfig) => void | Promise<void>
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
	}

	let {
		agentId,
		configuration,
		onSave,
		onCancel,
		saveLabel = 'Save',
		cancelLabel = 'Cancel',
		helperText = 'Please review and edit the options above, then click Save to apply your changes.',
		// bindable prop synced to parent via $effect
		hasChanges = $bindable(false)
	}: Props = $props()

	// Cron jobs need a persisted agent id; creation cannot edit them.
	const fields = $derived(
		(agentId === undefined
			? AGENT_FIELDS.filter((field) => field !== 'cronJobs')
			: AGENT_FIELDS) as readonly ConfigFieldName[]
	)
</script>

<ConfigEditor
	{agentId}
	{configuration}
	{fields}
	namePlaceholder={FIELD_CONFIGS.name.placeholder}
	{onSave}
	{onCancel}
	{saveLabel}
	{cancelLabel}
	{helperText}
	bind:hasChanges
>
	{#snippet extraPanel(field, config)}
		{#if field === 'userContext'}
			<ConfigTextField
				value={config.userContext ?? ''}
				config={FIELD_CONFIGS.userContext}
				onchange={(v) => {
					config.userContext = v
				}}
			/>
		{:else if field === 'heartbeat'}
			<HeartbeatEditor bind:heartbeat={config.heartbeat} />
		{:else if field === 'cronJobs' && agentId}
			<CronJobEditor {agentId} />
		{/if}
	{/snippet}
</ConfigEditor>
