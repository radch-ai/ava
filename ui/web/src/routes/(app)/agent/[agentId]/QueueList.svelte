<script lang="ts">
	import { CircleAlert, Pencil, SendHorizontal } from '@lucide/svelte'
	import { Button } from '#components/ui/button'
	import * as Tooltip from '#components/ui/tooltip'
	import type { QueueItem } from '#lib/types/gen/wstypes.gen'

	let {
		items,
		held = false,
		pendingIds = [],
		onedit,
		onsendnow
	}: {
		items: QueueItem[]
		held?: boolean
		/** Item ids with a mutation in flight; only those rows' controls
		 * disable. */
		pendingIds?: string[]
		onedit: (itemId: string) => void
		onsendnow: (itemId: string) => void
	} = $props()

	/** Queue kinds that render as commands: monospaced, never prose. */
	const commandKinds = new Set(['new_thread', 'shake', 'compact'])
</script>

<!-- The gateway-owned queue, oldest first: waiting prompts and
	paused entries live here — never in the conversation tail.
	The page renders this only with waiting work. -->
<div class="w-full space-y-1.5">
	<ul class="w-full list-none space-y-1.5" aria-label="Pending prompts">
		{#each items as item (item.id)}
			<li
				class="bg-overlay-dark/50 flex items-center gap-2 rounded-2xl px-3 py-1.5"
			>
				<span
					class="text-muted-foreground min-w-0 flex-1 truncate text-sm"
					class:font-mono={commandKinds.has(item.kind)}
				>
					{item.content}
				</span>
				<div class="flex shrink-0 items-center gap-0.5">
					<Button
						size="icon"
						variant="ghost"
						class="size-7 cursor-pointer"
						aria-label="Edit queued entry"
						disabled={pendingIds.includes(item.id)}
						onclick={() => onedit(item.id)}
					>
						<Pencil class="size-3.5" />
					</Button>
					{#if item.status === 'paused'}
						<Tooltip.Root>
							<Tooltip.Trigger>
								{#snippet child({ props })}
									<Button
										{...props}
										size="icon"
										variant="ghost"
										class="size-7 cursor-pointer"
										aria-label="Edit and resend"
										disabled={pendingIds.includes(item.id)}
										onclick={() => onedit(item.id)}
									>
										<CircleAlert class="size-3.5" />
									</Button>
								{/snippet}
							</Tooltip.Trigger>
							<Tooltip.Content>
								<span class="block">Pause reason: {item.pause_reason}.</span>
								<span class="block">Edit and resend</span>
							</Tooltip.Content>
						</Tooltip.Root>
					{:else}
						<Button
							size="icon"
							variant="ghost"
							class="size-7 cursor-pointer"
							aria-label="Send now"
							disabled={pendingIds.includes(item.id)}
							onclick={() => onsendnow(item.id)}
						>
							<SendHorizontal class="size-3.5" />
						</Button>
					{/if}
				</div>
			</li>
		{/each}
	</ul>
	{#if held}
		<p class="text-muted-foreground px-3 text-xs">
			Held — send a prompt or use send on a queued entry to continue.
		</p>
	{/if}
</div>
