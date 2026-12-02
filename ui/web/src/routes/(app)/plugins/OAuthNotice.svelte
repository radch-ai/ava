<script lang="ts">
	import { CircleCheck, TriangleAlert } from '@lucide/svelte'
	import type { OAuthNotice } from '#lib/services/oauth'

	let { notice }: { notice: OAuthNotice } = $props()
</script>

{#if notice.kind === 'error'}
	<p
		role="alert"
		class="bg-destructive/10 text-destructive flex items-start gap-2 rounded-lg p-3 text-sm"
	>
		<TriangleAlert class="mt-0.5 size-4 shrink-0" />
		<span>{notice.message}</span>
	</p>
{:else}
	<p
		role="status"
		class="bg-muted text-foreground flex items-start gap-2 rounded-lg p-3 text-sm"
	>
		<CircleCheck class="mt-0.5 size-4 shrink-0" />
		<span>{notice.message}</span>
	</p>
{/if}
