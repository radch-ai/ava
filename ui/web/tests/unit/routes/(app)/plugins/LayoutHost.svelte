<script lang="ts">
	import { SidebarProvider } from '#components/ui/sidebar'
	import type { McpServer } from '#lib/types/mcp'
	import type { Tool } from '#lib/types/tool'
	import PluginsLayout from '#routes/plugins/+layout.svelte'

	// The layout resolves the *app* sidebar through useSidebar() and
	// renders its own nested provider, so the host supplies the outer
	// context the app shell would normally provide.
	let {
		servers = [],
		serversError = null,
		tools = [],
		toolsError = null
	}: {
		servers?: McpServer[]
		serversError?: string | null
		tools?: Tool[]
		toolsError?: string | null
	} = $props()
</script>

<SidebarProvider>
	<PluginsLayout
		data={{
			agents: [],
			agentsError: null,
			servers,
			serversError,
			tools,
			toolsError
		}}
	>
		{#snippet children()}
			<!-- The sidebar is what is under test; children stay empty. -->
		{/snippet}
	</PluginsLayout>
</SidebarProvider>
