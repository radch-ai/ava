<script lang="ts">
	import type { Snippet } from 'svelte'

	// The shared tools section frame: a heading with count and the
	// bounded scrolling list every installed page renders its rows in.
	let {
		count,
		rows = undefined
	}: {
		count: number
		/** One <li> per tool; absent while the list is empty or failed. */
		rows?: Snippet
	} = $props()
</script>

<div class="space-y-2">
	<h2 class="text-sm font-medium">
		Tools
		<span class="text-muted-foreground font-normal">({count})</span>
	</h2>
	{#if rows}
		<div class="max-h-80 overflow-y-auto">
			<ul class="divide-border/20 divide-y">
				{@render rows()}
			</ul>
		</div>
	{/if}
</div>
