<script lang="ts">
	import CircleStop from '@lucide/svelte/icons/circle-stop'
	import Diamond from '@lucide/svelte/icons/diamond'
	import { Button, buttonVariants } from '#components/ui/button'
	import * as DropdownMenu from '#components/ui/dropdown-menu'
	import type { RunningSubagent } from '#lib/types/agent'
	import { resolve } from '$app/paths'

	// The running pill above the composer: the count of live subagent
	// tasks, and one row per task — its prompt, subagent, model, a link
	// to the subagent, and a stop button.
	let {
		runs,
		onStop
	}: {
		runs: RunningSubagent[]
		onStop: (executionId: string) => void
	} = $props()
</script>

<DropdownMenu.Root>
	<DropdownMenu.Trigger
		class="{buttonVariants({
			variant: 'secondary',
			size: 'sm'
		})} cursor-pointer rounded-full"
	>
		{runs.length}
		subagent{runs.length === 1 ? '' : 's'}
	</DropdownMenu.Trigger>
	<DropdownMenu.Portal>
		<DropdownMenu.Content align="end" class="w-80 p-1">
			{#each runs as run (run.executionId)}
				<div
					class="hover:bg-overlay-light flex items-center gap-2 rounded-xl px-2 py-1.5"
				>
					<a
						href={resolve('/(app)/subagents/[id]', { id: run.subagentId })}
						class="min-w-0 flex-1"
					>
						<div class="truncate text-sm">{run.initialPrompt}</div>
						<div
							class="text-muted-foreground flex items-center gap-1.5 text-xs"
						>
							<Diamond class="size-3" aria-hidden="true" />
							<span>{run.subagentName}</span>
							<span>·</span>
							<span>{run.model}</span>
						</div>
					</a>
					<Button
						size="icon-sm"
						variant="ghost"
						class="size-7 shrink-0 cursor-pointer"
						aria-label={`Stop ${run.subagentName}`}
						onclick={() => onStop(run.executionId)}
					>
						<CircleStop class="size-4" />
					</Button>
				</div>
			{/each}
		</DropdownMenu.Content>
	</DropdownMenu.Portal>
</DropdownMenu.Root>
