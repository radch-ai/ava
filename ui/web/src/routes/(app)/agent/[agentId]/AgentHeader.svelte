<script lang="ts">
	import { Settings } from '@lucide/svelte'
	import AgentIcon from '#components/agent-icons/index.svelte'
	import { Button, buttonVariants } from '#components/ui/button'
	import * as Tooltip from '#components/ui/tooltip'
	import type { AgentConfigWithIdentity, AgentIdentity } from '#lib/types/agent'
	import { invalidate } from '$app/navigation'
	import ConfigSheet from './ConfigSheet.svelte'
	import SubagentsMenu from './SubagentsMenu.svelte'

	let {
		agent,
		configuration,
		activeTab,
		onTabChange
	}: {
		agent: AgentIdentity
		configuration: AgentConfigWithIdentity
		activeTab: 'conversation' | 'activity'
		onTabChange: (tab: 'conversation' | 'activity') => void
	} = $props()

	let configSheetOpen = $state(false)

	// A save answers the new bundle; the route dependency refreshes the
	// authoritative copy. The override keeps the just-saved values visible
	// until that reload lands. The shell remounts this header per agent, so
	// the override and the open sheet never leak across agents.
	let savedConfiguration = $state<AgentConfigWithIdentity | null>(null)

	const currentConfiguration = $derived(savedConfiguration ?? configuration)

	function handleTabChange(tab: 'conversation' | 'activity') {
		// Only call onTabChange if switching to a different tab (idempotency)
		if (activeTab !== tab) {
			onTabChange(tab)
		}
	}

	function openSettings() {
		configSheetOpen = true
	}
</script>

<header class="flex w-full items-center justify-between p-2">
	<div class="flex items-center gap-2 text-sm">
		<AgentIcon name={agent.icon} size={16} />
		<span>{agent.name}</span>
	</div>
	<div class="flex items-center gap-6">
		<div class="flex items-center gap-2">
			<div role="tablist" class="ml-4 flex gap-4">
				{#each ['conversation', 'activity'] as tab (`tab-${tab}`)}
					<Button
						variant="link"
						size="sm"
						role="tab"
						tabindex={activeTab === tab ? 0 : -1}
						aria-selected={activeTab === tab}
						aria-controls="{tab}-panel"
						disabled={activeTab === tab}
						class={activeTab === tab
							? 'disabled:text-foreground disabled:opacity-100'
							: 'text-muted-foreground hover:text-primary cursor-pointer'}
						onclick={() => handleTabChange(tab as 'conversation' | 'activity')}
					>
						{tab.charAt(0).toUpperCase() + tab.slice(1)}
					</Button>
				{/each}
			</div>
		</div>
		<div class="flex items-center gap-1">
			<Tooltip.Root>
				<Tooltip.Trigger
					class={`${buttonVariants({ variant: 'ghost', size: 'icon-sm' })} cursor-pointer`}
					onclick={openSettings}
					aria-label="Open agent configuration"
				>
					<Settings />
				</Tooltip.Trigger>
				<Tooltip.Content>Agent Config</Tooltip.Content>
			</Tooltip.Root>
			<SubagentsMenu {agent} />
		</div>
	</div>
</header>

<ConfigSheet
	bind:isSheetOpened={configSheetOpen}
	closeSheet={() => (configSheetOpen = false)}
	configuration={currentConfiguration}
	agentId={agent.id}
	onSaved={(config) => {
		savedConfiguration = config
		// Refresh the persisted detail and the sidebar identity. Once
		// the reload lands the prop is authoritative again — drop the
		// override so later refreshes are never shadowed.
		void (async () => {
			await invalidate(`app:agent:${agent.id}`)
			await invalidate('app:agents')
			if (savedConfiguration === config) {
				savedConfiguration = null
			}
		})()
	}}
/>
