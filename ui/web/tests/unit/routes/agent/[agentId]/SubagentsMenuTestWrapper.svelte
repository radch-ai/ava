<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip'
	import type { AgentIdentity } from '#lib/types/agent'
	import SubagentsMenu from '#routes/agent/[agentId]/SubagentsMenu.svelte'

	let { agent }: { agent: AgentIdentity } = $props()
</script>

<Tooltip.Provider delayDuration={0}>
	<SubagentsMenu {agent} />
</Tooltip.Provider>
