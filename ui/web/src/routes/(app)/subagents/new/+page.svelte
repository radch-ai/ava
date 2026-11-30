<script lang="ts">
	import { Bot } from '@lucide/svelte'
	import { ConfigEditor } from '#components/agent-config'
	import {
		UnsavedChangesGuards,
		type UnsavedChangesGuardsExports
	} from '#components/unsaved-changes'
	import { isValidAgentName } from '#lib/agent-id'
	import { createSubagent } from '#lib/services/subagent'
	import {
		createDefaultSubagentConfig,
		SUBAGENT_FIELDS,
		type SubagentConfig,
		type SubagentIdentity
	} from '#lib/types/agent'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'

	let configuration = $state(createDefaultSubagentConfig())
	let hasChanges = $state(false)

	// Unsaved-changes protection — the editor confirms Cancel; navigation
	// and reload are guarded below (full level map in UnsavedChangesGuards).
	// Programmatic leaves (cancel, save-and-goto) run through bypassNavigation.
	let guard = $state<UnsavedChangesGuardsExports>()

	// ============================================================
	// PAGE ACTIONS
	// ============================================================

	function handleCancel() {
		void guard?.bypassNavigation(() => history.back())
	}

	async function handleSave(
		config: SubagentConfig & Pick<SubagentIdentity, 'name' | 'icon'>
	) {
		const name = config.name.trim()
		if (!name) return

		if (!isValidAgentName(name)) {
			throw new Error(
				'Invalid subagent name: use letters, digits and single spaces only'
			)
		}

		// The server derives the id from the display name and rejects
		// invalid or duplicate names; the client never invents an id.
		const created = await createSubagent({ ...config, name })
		// Refresh the subagent list so the sidebar shows the new row. Awaited
		// so the detail page's layout data already includes it.
		await invalidate('subagents:sidebar')
		await guard?.bypassNavigation(() =>
			goto(resolve('/(app)/subagents/[id]', { id: created.id }))
		)
	}
</script>

<div
	class="mx-auto flex h-dvh min-h-[28rem] w-full max-w-3xl flex-col px-4 py-8"
>
	<header class="mb-6 flex items-center gap-3">
		<Bot class="size-6" />
		<h1 class="text-2xl font-bold">New Subagent</h1>
	</header>

	<!-- Configuration Editor (full screen) -->
	<div class="flex-1 overflow-auto rounded-lg border">
		<ConfigEditor
			{configuration}
			fields={SUBAGENT_FIELDS}
			toolsEditor={false}
			namePlaceholder="Enter subagent name..."
			onSave={handleSave}
			onCancel={handleCancel}
			saveLabel="Create Subagent"
			cancelLabel="Cancel"
			helperText="Start by setting the subagent name, then configure its instructions and tools."
			bind:hasChanges
		/>
	</div>
</div>

<UnsavedChangesGuards bind:this={guard} {hasChanges} />
