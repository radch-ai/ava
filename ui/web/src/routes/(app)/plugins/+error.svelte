<script lang="ts">
	import { Button } from '#components/ui/button'
	import { invalidateAll } from '$app/navigation'
	import { resolve } from '$app/paths'
	import { page } from '$app/state'

	// A failed page load renders here, inside the Plugins layout, so the
	// Installed sidebar stays. A load error — an unavailable upstream or
	// an unexpected failure — reruns its load; a client error, such as a
	// malformed id or a vanished entry, is final and offers only the way
	// back.
	const retryable = $derived(page.status >= 500)
</script>

<svelte:head>
	<title>{page.status} — ava</title>
</svelte:head>

<div
	class="flex h-full flex-col items-center justify-center gap-4 p-8 text-center"
>
	<h1 class="text-4xl font-semibold">{page.status}</h1>
	<p class="text-muted-foreground">{page.error?.message}</p>
	<div class="flex gap-2">
		{#if retryable}
			<Button variant="outline" onclick={() => void invalidateAll()}
				>Retry</Button
			>
		{/if}
		<Button variant="outline" href={resolve('/(app)/plugins/catalog')}
			>Back to plugins</Button
		>
	</div>
</div>
