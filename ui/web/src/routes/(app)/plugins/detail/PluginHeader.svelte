<script lang="ts">
	import type { Snippet } from 'svelte'
	import PluginIcon from '../PluginIcon.svelte'

	let {
		name,
		canonicalName = undefined,
		iconUrl = undefined,
		actions = undefined
	}: {
		name: string
		/** The registry name, when the entry has one; absent for
		 * manual or local-only plugins. */
		canonicalName?: string
		iconUrl?: string
		/** Right-aligned page actions (Add, Remove, management). */
		actions?: Snippet
	} = $props()
</script>

<!-- The name block takes whatever the actions leave and truncates
     inside it; the actions keep their size and only wrap on a screen
     narrower than they are. -->
<header class="flex flex-wrap items-center justify-between gap-4">
	<div class="flex min-w-0 flex-1 items-center gap-4">
		<PluginIcon
			url={iconUrl ?? ''}
			class="bg-muted/40 size-12 shrink-0 rounded-xl"
		/>
		<div class="min-w-0">
			<h1 class="truncate text-2xl font-semibold tracking-tight" title={name}>
				{name}
			</h1>
			{#if canonicalName}
				<p class="text-muted-foreground truncate font-mono text-xs">
					{canonicalName}
				</p>
			{/if}
		</div>
	</div>
	{#if actions}
		<div class="flex shrink-0 items-center gap-2">{@render actions()}</div>
	{/if}
</header>
