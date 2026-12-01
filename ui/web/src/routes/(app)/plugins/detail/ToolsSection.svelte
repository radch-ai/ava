<script lang="ts">
	import type { Snippet } from 'svelte'

	// The shared tools section frame: a heading with count, an optional
	// heading-right gate (an MCP server's global switch), an optional
	// muted rule line under it, and the bounded scrolling list every
	// installed page renders its rows in.
	let {
		count,
		gate = undefined,
		hint = undefined,
		rows = undefined
	}: {
		count: number
		/** Heading-right control (a server-wide enable switch). */
		gate?: Snippet
		/** Muted rule line under the heading: the gate's semantics. */
		hint?: Snippet
		/** One <li> per tool; absent while the list is empty or failed. */
		rows?: Snippet
	} = $props()
</script>

<div class="space-y-2">
	<div class="flex items-center justify-between gap-4">
		<h2 class="text-sm font-medium">
			Tools
			<span class="text-muted-foreground font-normal">({count})</span>
		</h2>
		{#if gate}
			{@render gate()}
		{/if}
	</div>
	{#if hint}
		{@render hint()}
	{/if}
	{#if rows}
		<div class="max-h-80 overflow-y-auto">
			<ul class="divide-border/20 divide-y">
				{@render rows()}
			</ul>
		</div>
	{/if}
</div>
