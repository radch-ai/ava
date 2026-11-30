<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip'
	import type { AgentIdentity } from '#lib/types/agent'
	import SubagentsMenu from '#routes/agent/[agentId]/SubagentsMenu.svelte'

	let { agents }: { agents: AgentIdentity[] } = $props()
</script>

<Tooltip.Provider delayDuration={0}>
	{#each agents as agent (agent.id)}
		<SubagentsMenu {agent} />
	{/each}
</Tooltip.Provider>
