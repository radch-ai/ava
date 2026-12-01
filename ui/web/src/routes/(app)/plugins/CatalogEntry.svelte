<script lang="ts">
	import { LoaderCircle, Plus } from '@lucide/svelte'
	import { Button } from '#components/ui/button'
	import type { CatalogServer } from '#lib/types/catalog'
	import { encodeCatalogSlug } from '#lib/utils/catalog-slug'
	import { resolve } from '$app/paths'
	import PluginIcon from './PluginIcon.svelte'

	let {
		server,
		busy = false,
		onadd
	}: {
		server: CatalogServer
		/** True while this entry's install template resolves. */
		busy?: boolean
		/** Opens the prefilled setup dialog for this entry. */
		onadd?: () => void
	} = $props()

	// The published title is an offer; the canonical name is the truth.
	let label = $derived(server.title || server.name)
	// The row's identity block opens the entry's page; + stays a
	// sibling action, so adding never navigates.
	let href = $derived(
		resolve('/(app)/plugins/catalog/[slugid]', {
			slugid: encodeCatalogSlug(server.name)
		})
	)
</script>

<div
	class="hover:bg-muted/50 flex w-full items-center gap-1 rounded-lg p-2 transition-colors"
	data-catalog-entry
>
	<a
		{href}
		aria-label={label}
		class="focus-visible:ring-ring flex min-w-0 flex-1 items-center gap-3 rounded-md focus-visible:ring-2 focus-visible:outline-none"
	>
		<!-- Fixed icon slot: a remote icon or the one shared fallback, so
		     the text column never shifts between entries. -->
		<PluginIcon
			url={server.iconUrl ?? ''}
			class="bg-muted/40 size-9 rounded-md"
			iconClass="size-5"
		/>
		<div class="min-w-0 flex-1">
			<p class="truncate text-sm font-medium">{label}</p>
			<p class="text-muted-foreground truncate text-sm">{server.description}</p>
		</div>
	</a>
	{#if onadd}
		<Button
			size="icon"
			variant="ghost"
			class="size-8 shrink-0"
			aria-label={`Add ${label}`}
			title="Add"
			onclick={() => onadd?.()}
			disabled={busy}
		>
			{#if busy}
				<LoaderCircle class="size-4 animate-spin" />
			{:else}
				<Plus class="size-4" />
			{/if}
		</Button>
	{/if}
</div>
