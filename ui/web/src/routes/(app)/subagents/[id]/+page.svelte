<script lang="ts">
	import { ConfigEditor } from '#components/agent-config'
	import AgentIcon from '#components/agent-icons/index.svelte'
	import {
		UnsavedChangesGuards,
		type UnsavedChangesGuardsExports
	} from '#components/unsaved-changes'
	import { isValidAgentName } from '#lib/agent-id'
	import { updateSubagentConfig } from '#lib/services/subagent'
	import {
		getChangedFields,
		SUBAGENT_FIELDS,
		type SubagentConfig,
		type SubagentConfigWithIdentity,
		type SubagentEditableFields,
		type SubagentIdentity
	} from '#lib/types/agent'
	import { invalidate } from '$app/navigation'
	import type { PageData } from './$types'
	import AvailableToSection from './AvailableToSection.svelte'

	let { data }: { data: PageData } = $props()

	// The saved baseline the dirty set compares against. The override is
	// scoped to the subagent it saved: the route stays mounted across
	// subagents, so A's saved row must never baseline B's editor.
	let savedBaseline = $state<{
		id: string
		config: SubagentConfigWithIdentity
	} | null>(null)
	const original = $derived(
		savedBaseline?.id === data.identity.id ? savedBaseline.config : data.config
	)
	let hasChanges = $state(false)

	let guard = $state<UnsavedChangesGuardsExports>()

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

		// Only changed fields ride the patch: the backend keeps absent
		// fields' stored values — no heartbeat or cron call anywhere.
		const changed = new Set(getChangedFields(config, original, SUBAGENT_FIELDS))
		const patch: SubagentEditableFields = {}
		if (changed.has('name')) patch.name = name
		if (changed.has('icon')) patch.icon = config.icon
		if (changed.has('soul')) patch.soul = config.soul
		if (changed.has('operatingInstructions'))
			patch.operatingInstructions = config.operatingInstructions
		if (changed.has('toolsContext')) patch.toolsContext = config.toolsContext

		const saved = await updateSubagentConfig(data.identity.id, patch)
		// name/icon feed the sidebar entry, so refetch the list.
		await invalidate('subagents:sidebar')
		savedBaseline = { id: data.identity.id, config: saved }
	}
</script>

<svelte:head>
	<title>{data.identity.name} — ava</title>
</svelte:head>

<div
	class="mx-auto flex h-dvh min-h-[28rem] w-full max-w-5xl flex-col px-4 py-8"
>
	<header class="mb-6 flex items-center gap-3">
		<AgentIcon name={data.identity.icon} size={24} />
		<div>
			<h1 class="text-2xl font-bold">{data.identity.name}</h1>
			<p class="text-muted-foreground text-sm">Subagent configuration</p>
		</div>
	</header>

	<!-- Same shell as New Agent: the configuration box fills the height on
	     the left; the team list takes a proportional share of the width
	     beside it (one third of the row, never a static pixel width) and
	     scrolls inside its own column, so it never grows taller than the
	     configuration box. The row is keyed as a unit: the editor clones
	     its configuration once, so a subagent switch must remount it
	     against the new baseline, and the team section resets with it. -->
	{#key data.identity.id}
		<div class="flex min-h-0 flex-1 gap-6">
			<div class="min-w-0 flex-1 overflow-auto rounded-lg border">
				<ConfigEditor
					configuration={original}
					fields={SUBAGENT_FIELDS}
					toolsEditor={false}
					namePlaceholder="Enter subagent name..."
					onSave={handleSave}
					onCancel={handleCancel}
					bind:hasChanges
				/>
			</div>

			<aside class="flex min-h-0 w-[28%] min-w-48 shrink-0 flex-col">
				<AvailableToSection
					subagentId={data.identity.id}
					subagentName={data.identity.name}
					agents={data.memberships}
					loadError={data.membershipsError}
				/>
			</aside>
		</div>
	{/key}
</div>

<UnsavedChangesGuards bind:this={guard} {hasChanges} />
