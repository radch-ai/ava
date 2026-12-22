<script lang="ts">
	import type { ThreadItem } from '#lib/types/agent'
	import MarkdownBody from './MarkdownBody.svelte'

	let { item }: { item: ThreadItem } = $props()
	const result = $derived(item.subagentResult)
	// The stored text is a header line and then the report or the reason.
	const body = $derived(item.content.slice(item.content.indexOf('\n') + 1))
</script>

<div
	data-testid="subagent-report"
	class="bg-overlay-dark/40 border-border/60 w-full rounded-2xl px-5 py-3"
>
	<div
		class="text-muted-foreground mb-1 flex items-center gap-2 text-xs font-medium"
	>
		<span>{result?.subagent}</span>
		<span>·</span>
		<span class="text-foreground">{result?.status}</span>
	</div>
	<MarkdownBody content={body} />
</div>
