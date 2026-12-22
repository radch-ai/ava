<script lang="ts">
	import { fly } from 'svelte/transition'
	import { Button } from '#components/ui/button'

	// The Stop drawer: after Stop ends the parent's run, children of the
	// agent may still be running. It names them and offers to stop them
	// too, then slides back when its timer closes it.
	let {
		names,
		onStopThem
	}: {
		names: string[]
		onStopThem: () => void
	} = $props()
</script>

<div
	transition:fly={{ y: 8, duration: 200 }}
	class="bg-overlay-dark/70 mb-2 flex items-center gap-3 rounded-2xl px-4 py-2.5 text-sm"
	role="status"
>
	<span class="text-muted-foreground min-w-0 flex-1 truncate">
		Subagents still running: {names.join(', ')}
	</span>
	<Button
		size="sm"
		variant="outline"
		class="cursor-pointer"
		onclick={onStopThem}
	>
		Stop them
	</Button>
</div>
