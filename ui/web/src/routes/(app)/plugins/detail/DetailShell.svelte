<script lang="ts">
	import type { Snippet } from 'svelte'

	let { children }: { children: Snippet } = $props()
</script>

<!-- The shared detail column: the catalog's content width convention
     (the +2rem absorbs this padding), normal page scrolling, and the
     one disclaimer every plugin page ends with. -->
<div
	class="mx-auto w-full space-y-8 px-6 py-8 md:max-w-[calc(var(--content-max-width)+2rem)]"
>
	{@render children()}
	<p class="text-muted-foreground text-xs leading-relaxed">
		Plugins can receive data supplied to their tools and access connected
		services according to the permissions you grant. Connect only plugins you
		trust, review their documentation, and limit access to what you need.
	</p>
</div>
