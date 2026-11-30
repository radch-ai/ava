<script lang="ts">
	import type { SubagentIdentity } from '#lib/types/agent'
	import SubagentsLayout from '#routes/subagents/+layout.svelte'

	let {
		subagents = [],
		subagentsError = null
	}: {
		subagents?: SubagentIdentity[]
		subagentsError?: string | null
	} = $props()
</script>

<SubagentsLayout
	data={{
		agents: [],
		agentsError: null,
		subagents,
		subagentsError
	}}
>
	{#snippet children()}
		<!-- The sidebar is what is under test; children stay empty. -->
	{/snippet}
</SubagentsLayout>
