<script lang="ts">
	import type { Snippet } from 'svelte'
	import * as Tooltip from '#components/ui/tooltip'
	import type { ActivityFeed } from '#lib/services/agent'
	import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
	import AgentShell from '#routes/agent/[agentId]/AgentShell.svelte'

	interface ThreadItem {
		id: string
		role: 'user' | 'assistant' | 'divider'
		content: string
	}

	let {
		agent,
		configuration = {
			...agent,
			soul: { personality: '', identity: '' },
			userContext: '',
			operatingInstructions: '',
			toolsContext: '',
			heartbeat: {
				enabled: false,
				duration: '1hr',
				content: '',
				model: undefined
			}
		},
		activeTab = 'conversation',
		onTabChange = () => {},
		threadItems,
		threadError,
		isLoadingThread,
		threadNextCursor,
		threadIsLoadingMore,
		threadLoadMoreError,
		onThreadLoadMore,
		activityFeed,
		activityError,
		isLoadingActivity,
		onActivityLoadMore,
		children
	}: {
		agent: AgentIdentity
		configuration?: AgentConfigWithIdentity
		activeTab?: 'conversation' | 'activity'
		onTabChange?: (tab: 'conversation' | 'activity') => void
		threadItems?: ThreadItem[]
		threadError?: string | null
		isLoadingThread?: boolean
		threadNextCursor?: string | null
		threadIsLoadingMore?: boolean
		threadLoadMoreError?: string | null
		onThreadLoadMore?: () => void
		activityFeed?: ActivityFeed | null
		activityError?: string | null
		isLoadingActivity?: boolean
		onActivityLoadMore?: (feed: ActivityFeed) => void
		children?: Snippet
	} = $props()
</script>

<Tooltip.Provider>
	<AgentShell
		{agent}
		{configuration}
		{activeTab}
		{onTabChange}
		{threadItems}
		{threadError}
		{isLoadingThread}
		{threadNextCursor}
		{threadIsLoadingMore}
		{threadLoadMoreError}
		{onThreadLoadMore}
		{activityFeed}
		{activityError}
		{isLoadingActivity}
		{onActivityLoadMore}
	>
		{#if children}
			{@render children()}
		{/if}
	</AgentShell>
</Tooltip.Provider>
