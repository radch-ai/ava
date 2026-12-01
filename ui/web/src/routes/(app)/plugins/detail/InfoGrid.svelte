<script lang="ts">
	import { ExternalLink } from '@lucide/svelte'

	let {
		rows
	}: {
		rows: Array<{
			label: string
			value?: string
			/** External destination: rendered as the icon link the label
			 * names, never as guessed URL text. */
			href?: string
			/** Discrete values (transports) rendered as chips. */
			chips?: string[]
		}>
	} = $props()

	// Only supported facts render: an absent value removes its row
	// rather than leaving an empty placeholder.
	const visible = $derived(
		rows.filter(
			(row) =>
				(row.chips?.length ?? 0) > 0 ||
				(row.value ?? '') !== '' ||
				(row.href ?? '') !== ''
		)
	)
</script>

{#if visible.length > 0}
	<section class="space-y-3">
		<h2 class="text-sm font-medium">Information</h2>
		<dl class="divide-border/40 divide-y text-sm">
			{#each visible as row (row.label)}
				<div
					class="grid grid-cols-1 gap-1 py-2 sm:grid-cols-[8rem_1fr] sm:gap-3"
				>
					<dt class="text-muted-foreground">{row.label}</dt>
					<dd class="min-w-0 break-words">
						{#if row.chips}
							<div class="flex flex-wrap gap-1.5">
								{#each row.chips as chip (chip)}
									<span
										class="bg-muted rounded-md px-1.5 py-0.5 text-xs font-medium"
									>
										{chip}
									</span>
								{/each}
							</div>
						{:else if row.href}
							<a
								href={row.href}
								target="_blank"
								rel="noreferrer noopener"
								class="text-muted-foreground hover:text-foreground focus-visible:ring-ring inline-flex rounded-sm focus-visible:ring-2 focus-visible:outline-none"
								aria-label={`Open ${row.label} in a new tab`}
							>
								<ExternalLink class="size-4" />
							</a>
						{:else}
							{row.value}
						{/if}
					</dd>
				</div>
			{/each}
		</dl>
	</section>
{/if}
