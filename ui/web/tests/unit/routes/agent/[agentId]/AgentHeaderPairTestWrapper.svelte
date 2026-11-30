<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip'
	import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
	import AgentHeader from '#routes/agent/[agentId]/AgentHeader.svelte'

	let {
		agents,
		configurations,
		activeTab = 'conversation',
		onTabChange = () => {}
	}: {
		agents: AgentIdentity[]
		configurations: AgentConfigWithIdentity[]
		activeTab?: 'conversation' | 'activity'
		onTabChange?: (tab: 'conversation' | 'activity') => void
	} = $props()
</script>

<Tooltip.Provider delayDuration={0}>
	{#each agents as agent, index (agent.name)}
		<AgentHeader
			{agent}
			configuration={{ ...configurations[index], ...agent }}
			{activeTab}
			{onTabChange}
		/>
	{/each}
</Tooltip.Provider>
