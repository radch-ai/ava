<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip'
	import type { QueueItem } from '#lib/types/gen/wstypes.gen'
	import QueueList from '#routes/agent/[agentId]/QueueList.svelte'

	let {
		items,
		held = false,
		pendingIds = [],
		onedit,
		onsendnow
	}: {
		items: QueueItem[]
		held?: boolean
		pendingIds?: string[]
		onedit: (itemId: string) => void
		onsendnow: (itemId: string) => void
	} = $props()
</script>

<Tooltip.Provider>
	<QueueList {items} {held} {pendingIds} {onedit} {onsendnow} />
</Tooltip.Provider>
