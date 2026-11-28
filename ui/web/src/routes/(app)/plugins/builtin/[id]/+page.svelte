<script lang="ts">
	import { SvelteMap } from 'svelte/reactivity'
	import { Switch } from '#components/ui/switch'
	import { toggleTool } from '#lib/services/tools'
	import type { Tool } from '#lib/types/tool'
	import { createToggleQueue } from '#lib/utils/toggle-queue.svelte'
	import { invalidate } from '$app/navigation'
	import type { PageData } from './$types'

	let { data }: { data: PageData } = $props()

	// The same optimistic gate queue the server pages use, over the
	// single row this page is.
	let saved = new SvelteMap<string, boolean>()
	let toggleError = $state<string | null>(null)
	const queue = createToggleQueue<Tool>({
		apply: async (tool, enabled) => {
			const confirmed = await toggleTool(tool.id, { enabled })
			saved.set(tool.id, confirmed.enabled)
			// The sidebar's row dims with the gate; nothing else shows it.
			void invalidate('plugins:sidebar')
			return confirmed.enabled
		},
		persisted: (tool) => saved.get(tool.id) ?? data.tool.enabled,
		rowFor: (id) => (data.tool.id === id ? data.tool : undefined),
		onError: (message) => (toggleError = message)
	})
</script>

<svelte:head>
	<title>{data.tool.name} — ava</title>
</svelte:head>

<div class="mx-auto max-w-[var(--content-max-width)] space-y-6 px-6 py-8">
	<header class="flex items-center justify-between gap-4 border-b pb-4">
		<h1 class="text-2xl font-semibold tracking-tight">{data.tool.name}</h1>
		<Switch
			class="ml-2.5"
			aria-label={`Enable ${data.tool.name} globally`}
			checked={queue.displayed(data.tool)}
			onCheckedChange={() => queue.toggle(data.tool)}
		/>
	</header>

	{#if toggleError}
		<p class="bg-destructive/10 text-destructive rounded-lg p-4">
			{toggleError}
		</p>
	{/if}

	{#if data.tool.description}
		<p class="text-muted-foreground text-sm">{data.tool.description}</p>
	{/if}
</div>
