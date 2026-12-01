<script lang="ts">
	import { Puzzle } from '@lucide/svelte'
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

	// The avatar primitive owns the load probe; the keyed remount keeps
	// a new URL from inheriting the previous one's settled status.
	let status: 'loading' | 'loaded' | 'error' = $state('loading')
</script>

{#key url}
	<Avatar class={className} bind:loadingStatus={status}>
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
