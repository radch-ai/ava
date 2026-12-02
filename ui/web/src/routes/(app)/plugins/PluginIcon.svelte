<script lang="ts">
	import { Puzzle } from '@lucide/svelte'
	import { SvelteMap } from 'svelte/reactivity'
	import { Avatar, AvatarFallback, AvatarImage } from '#components/ui/avatar'

	let {
		url = '',
		class: className = '',
		iconClass = 'size-6'
	}: {
		/** Remote icon URL; an empty value renders the fallback alone. */
		url?: string
		/** Container size and radius come from the caller. */
		class?: string
		/** Fallback glyph size. */
		iconClass?: string
	} = $props()

	// The avatar primitive owns the load probe. One status per URL: the
	// Avatar re-created by the key block reads its own entry, so it never
	// inherits the previous URL's settled value — bits-ui skips probing a
	// URL it believes already loaded.
	const probes = new SvelteMap<string, 'loading' | 'loaded' | 'error'>()
	let status = $derived(probes.get(url) ?? 'loading')
</script>

{#key url}
	<Avatar
		class={className}
		bind:loadingStatus={
			() => probes.get(url) ?? 'loading',
			(next) => probes.set(url, next)
		}
	>
		{#if url}
			<AvatarImage
				src={url}
				alt=""
				loading="lazy"
				decoding="async"
				referrerpolicy="no-referrer"
				class="size-full object-contain"
			/>
		{/if}
		{#if !url || status === 'error'}
			<AvatarFallback class="rounded-none bg-transparent">
				<Puzzle class="text-muted-foreground {iconClass}" />
			</AvatarFallback>
		{/if}
	</Avatar>
{/key}
