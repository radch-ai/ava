<script lang="ts">
	import { SidebarProvider } from '#components/ui/sidebar'
	import type { GetInstalledResponse } from '#lib/types/installed'
	import PluginsLayout from '#routes/plugins/+layout.svelte'

	// The layout resolves the *app* sidebar through useSidebar() and
	// renders its own nested provider, so the host supplies the outer
	// context the app shell would normally provide. Data is the lean
	// installed listing the layout's load answers.
	let {
		installed = { servers: [], builtinTools: [] },
		installedError = null
	}: {
		installed?: GetInstalledResponse
		installedError?: string | null
	} = $props()
</script>

<SidebarProvider>
	<PluginsLayout
		data={{ agents: [], agentsError: null, installed, installedError }}
	>
		{#snippet children()}
			<!-- The sidebar is what is under test; children stay empty. -->
		{/snippet}
	</PluginsLayout>
</SidebarProvider>
