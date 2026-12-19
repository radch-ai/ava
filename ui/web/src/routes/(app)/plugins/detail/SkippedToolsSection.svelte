<script lang="ts">
	import type { McpSkippedTool } from '#lib/types/mcp'

	// The tools a listing reported and the catalog left out, each with
	// why. No switches here: a skipped tool is not in the catalog.
	let {
		count,
		tools
	}: {
		/** Every tool the last listing left out. */
		count: number
		/** The entries the backend kept: at most 32, in listing order. */
		tools: McpSkippedTool[]
	} = $props()
</script>

<div class="space-y-2">
	<h2 class="text-sm font-medium">
		Skipped tools
		<span class="text-muted-foreground font-normal">({count})</span>
	</h2>
	<p class="text-muted-foreground text-xs">
		Left out by the last refresh. Fix them on the server, then refresh.
	</p>
	<ul class="divide-border/20 divide-y text-sm">
		{#each tools as tool (tool.position)}
			<li class="py-1">
				{tool.name || `Tool ${tool.position}`}
				— {tool.message}
			</li>
		{/each}
	</ul>
	{#if count > tools.length}
		<p class="text-muted-foreground text-xs">
			Showing the first {tools.length}.
		</p>
	{/if}
</div>
