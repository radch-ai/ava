<script lang="ts">
	let { description }: { description: string } = $props()
</script>

<!-- The complete published text, never clipped to a preview. Absent
     content removes the section instead of leaving an empty block. -->
{#if description}
	<section class="space-y-2">
		<h2 class="text-sm font-medium">Description</h2>
		<p class="text-sm leading-relaxed">{description}</p>
	</section>
{/if}
