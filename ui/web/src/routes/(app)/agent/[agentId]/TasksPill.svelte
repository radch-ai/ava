<script lang="ts">
	import CircleStop from '@lucide/svelte/icons/circle-stop'
	import Diamond from '@lucide/svelte/icons/diamond'
	import LoaderCircle from '@lucide/svelte/icons/loader-circle'
	import { Button, buttonVariants } from '#components/ui/button'
	import * as DropdownMenu from '#components/ui/dropdown-menu'
	import type { RunningTask } from '#lib/types/agent'

	// The running pill above the composer: the count of live tasks, and a
	// bounded scrollable list with one row per task — its prompt, subagent,
	// model, and a stop button.
	let {
		tasks,
		onStop
	}: {
		tasks: RunningTask[]
		onStop: (taskId: string) => void
	} = $props()
</script>

<DropdownMenu.Root>
	<DropdownMenu.Trigger
		class="{buttonVariants({
			variant: 'secondary',
			size: 'sm'
		})} cursor-pointer gap-1.5 rounded-full"
	>
		<LoaderCircle
			class="size-3.5 animate-spin"
			data-testid="tasks-spinner"
			aria-hidden="true"
		/>
		{tasks.length}
		task{tasks.length === 1 ? '' : 's'}
		running
	</DropdownMenu.Trigger>
	<DropdownMenu.Portal>
		<DropdownMenu.Content align="end" class="max-h-80 w-80 overflow-y-auto p-1">
			{#each tasks as task (task.taskId)}
				<div
					class="hover:bg-overlay-light flex items-center gap-2 rounded-xl px-2 py-1.5"
				>
					<div class="min-w-0 flex-1">
						<div class="truncate text-sm">{task.initialPrompt}</div>
						<div
							class="text-muted-foreground flex items-center gap-1.5 text-xs"
						>
							<Diamond class="size-3" aria-hidden="true" />
							<span>{task.subagentName}</span>
							<span>·</span>
							<span>{task.model}</span>
						</div>
					</div>
					<Button
						size="icon-sm"
						variant="ghost"
						class="size-7 shrink-0 cursor-pointer"
						aria-label={`Stop ${task.subagentName}`}
						onclick={() => onStop(task.taskId)}
					>
						<CircleStop class="size-4" />
					</Button>
				</div>
			{/each}
		</DropdownMenu.Content>
	</DropdownMenu.Portal>
</DropdownMenu.Root>
