<script lang="ts">
	// The gateway sends the model at most this many code points of a
	// server's instructions (mcpInstructionsCut, gateway/internal/agent).
	// The page shows the whole stored text and names the cut.
	const MODEL_CUT = 4096

	let { instructions }: { instructions?: string } = $props()
</script>

<!-- What the server tells the model: its scrubbed initialize reply,
     verbatim. A server that publishes none keeps the section and says so. -->
<section class="space-y-2">
	<h2 class="text-sm font-medium">Server instructions</h2>
	{#if instructions}
		<p class="text-muted-foreground text-xs">
			Sent with every run that has this server's tools.
		</p>
		{#if [...instructions].length > MODEL_CUT}
			<p class="text-muted-foreground text-xs">
				The model receives only the first 4,096 characters of these
				instructions.
			</p>
		{/if}
		<div class="text-sm leading-relaxed break-words whitespace-pre-wrap">
			{instructions}
		</div>
	{:else}
		<p class="text-muted-foreground text-sm">
			This server publishes no instructions for the model.
		</p>
	{/if}
</section>
