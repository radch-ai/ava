<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip'
	import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
	import AgentHeader from '#routes/agent/[agentId]/AgentHeader.svelte'

	let {
		agent,
		configuration,
		activeTab = 'conversation',
		onTabChange = () => {}
	}: {
		agent: AgentIdentity
		configuration: AgentConfigWithIdentity
		activeTab?: 'conversation' | 'activity'
		onTabChange?: (tab: 'conversation' | 'activity') => void
	} = $props()

	const currentConfiguration = $derived({
		...configuration,
		...agent
	})
</script>

<Tooltip.Provider>
	<AgentHeader
		{agent}
		configuration={currentConfiguration}
		{activeTab}
		{onTabChange}
	/>
</Tooltip.Provider>
