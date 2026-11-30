<script lang="ts">
	import { CircleMinus, Users } from '@lucide/svelte'
	import AgentIcon from '#components/agent-icons/index.svelte'
	import * as AlertDialog from '#components/ui/alert-dialog'
	import { Button, buttonVariants } from '#components/ui/button'
	import * as DropdownMenu from '#components/ui/dropdown-menu'
	import * as Tooltip from '#components/ui/tooltip'
	import {
		getAgentSubagents,
		setAgentSubagentEnabled
	} from '#lib/services/subagent'
	import type { AgentIdentity, SubagentWithMembership } from '#lib/types/agent'
	import { errorMessage } from '#lib/utils/errors'
	import { goto } from '$app/navigation'
	import { resolve } from '$app/paths'

	// The header's subagent membership control: one read per menu
	// opening feeds both lists; every write goes through the
	// confirmation dialog below. The shell remounts this per agent,
	// so the open read and dialog never leak across agents.
	let { agent }: { agent: AgentIdentity } = $props()

	type Read =
		| { phase: 'loading' }
		| { phase: 'error'; message: string }
		| { phase: 'loaded'; subagents: SubagentWithMembership[] }

	type Pending = {
		subagent: SubagentWithMembership
		action: 'attach' | 'remove'
	}

	let read = $state<Read>({ phase: 'loading' })
	// A read belongs to one opening; the generation keeps a slow
	// earlier read from overwriting a newer one after close/reopen.
	let readGeneration = 0
	let menuOpen = $state(false)
	let pending = $state<Pending | null>(null)
	let writeError = $state<string | null>(null)
	let saving = $state(false)
	let triggerRef = $state<HTMLButtonElement | null>(null)

	// `pending` keeps the chosen pair until the next choose(), so the
	// closing dialog renders it through the exit animation instead of
	// flashing an unnamed title while `dialogOpen` is already false.
	let dialogOpen = $state(false)

	const enabledSubagents = $derived(
		read.phase === 'loaded' ? read.subagents.filter((s) => s.enabled) : []
	)
	const disabledSubagents = $derived(
		read.phase === 'loaded' ? read.subagents.filter((s) => !s.enabled) : []
	)

	async function handleMenuOpenChange(open: boolean): Promise<void> {
		menuOpen = open
		if (!open) return
		const generation = ++readGeneration
		read = { phase: 'loading' }
		try {
			const subagents = await getAgentSubagents(agent.id)
			if (generation !== readGeneration) return
			read = { phase: 'loaded', subagents }
		} catch (e) {
			if (generation !== readGeneration) return
			read = {
				phase: 'error',
				message: errorMessage(e, 'Failed to load subagents.')
			}
		}
	}

	function choose(
		subagent: SubagentWithMembership,
		action: 'attach' | 'remove'
	): void {
		pending = { subagent, action }
		writeError = null
		dialogOpen = true
	}

	function closeDialog(): void {
		dialogOpen = false
		writeError = null
		triggerRef?.focus()
	}

	function handleDialogOpenChange(open: boolean): void {
		// A write in flight keeps the dialog open.
		if (!open && saving) return
		closeDialog()
	}

	async function confirmChange(): Promise<void> {
		if (!pending || saving) return
		const { subagent, action } = pending
		saving = true
		writeError = null
		try {
			await setAgentSubagentEnabled(agent.id, subagent.id, action === 'attach')
			closeDialog()
		} catch (e) {
			writeError = errorMessage(
				e,
				action === 'attach'
					? 'Failed to attach subagent.'
					: 'Failed to remove subagent.'
			)
		} finally {
			saving = false
		}
	}
</script>

<DropdownMenu.Root bind:open={menuOpen} onOpenChange={handleMenuOpenChange}>
	<Tooltip.Root>
		<Tooltip.Trigger>
			{#snippet child({ props })}
				<DropdownMenu.Trigger
					{...props}
					bind:ref={triggerRef}
					class="{buttonVariants({
						variant: 'ghost',
						size: 'icon-sm'
					})} cursor-pointer"
					aria-label="Subagents for {agent.name}"
				>
					<Users />
				</DropdownMenu.Trigger>
			{/snippet}
		</Tooltip.Trigger>
		<Tooltip.Content>Subagents</Tooltip.Content>
	</Tooltip.Root>
	<DropdownMenu.Portal>
		<DropdownMenu.Content align="end" class="w-48">
			<DropdownMenu.Sub>
				<DropdownMenu.SubTrigger
					class="{buttonVariants({
						variant: 'secondary',
						size: 'sm'
					})} w-full justify-start font-medium"
				>
					Attach subagents
				</DropdownMenu.SubTrigger>
				<DropdownMenu.Portal>
					<DropdownMenu.SubContent class="max-h-64 w-44 overflow-y-auto">
						{#if read.phase === 'loading'}
							<p class="text-muted-foreground px-2 py-1.5 text-sm">
								Loading subagents…
							</p>
						{:else if read.phase === 'error'}
							<p class="text-destructive px-2 py-1.5 text-sm">
								{read.message}
							</p>
						{:else if disabledSubagents.length === 0}
							<p class="text-muted-foreground px-2 py-1.5 text-sm">
								No subagents available to attach
							</p>
						{:else}
							{#each disabledSubagents as subagent (subagent.id)}
								<DropdownMenu.Item onSelect={() => choose(subagent, 'attach')}>
									<AgentIcon name={subagent.icon} size={16} />
									<span class="truncate">{subagent.name}</span>
								</DropdownMenu.Item>
							{/each}
						{/if}
					</DropdownMenu.SubContent>
				</DropdownMenu.Portal>
			</DropdownMenu.Sub>
			<DropdownMenu.Separator />
			<div class="max-h-64 overflow-y-auto">
				{#if read.phase === 'loading'}
					<p class="text-muted-foreground px-2 py-1.5 text-sm">
						Loading subagents…
					</p>
				{:else if read.phase === 'error'}
					<p class="text-destructive px-2 py-1.5 text-sm">{read.message}</p>
				{:else if enabledSubagents.length === 0}
					<p class="text-muted-foreground px-2 py-1.5 text-sm">
						No subagents attached
					</p>
				{:else}
					{#each enabledSubagents as subagent (subagent.id)}
						<DropdownMenu.Item
							class="min-w-0 has-[button:hover]:data-highlighted:bg-transparent has-[button:hover]:data-highlighted:text-foreground"
							onSelect={() =>
								void goto(
									resolve('/(app)/subagents/[id]', { id: subagent.id })
								)}
						>
							<AgentIcon name={subagent.icon} size={16} />
							<span class="truncate">{subagent.name}</span>
							<Button
								variant="ghost"
								size="icon-sm"
								class="ml-auto h-5 w-5 cursor-pointer hover:text-destructive"
								aria-label="Remove {subagent.name} from {agent.name}"
								onclick={(e) => {
									// Row action only: no navigation, and the
									// menu must get out of the dialog's way.
									e.stopPropagation()
									menuOpen = false
									choose(subagent, 'remove')
								}}
							>
								<CircleMinus
									size={16}
									class="text-current"
									aria-hidden="true"
								/>
							</Button>
						</DropdownMenu.Item>
					{/each}
				{/if}
			</div>
		</DropdownMenu.Content>
	</DropdownMenu.Portal>
</DropdownMenu.Root>

<AlertDialog.Root open={dialogOpen} onOpenChange={handleDialogOpenChange}>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>
				{#if pending?.action === 'attach'}
					Attach {pending.subagent.name} to {agent.name}?
				{:else}
					Remove {pending?.subagent.name} from {agent.name}?
				{/if}
			</AlertDialog.Title>
			<AlertDialog.Description>
				{#if pending?.action === 'attach'}
					{agent.name}
					will use {pending.subagent.name}. Its configuration stays unchanged,
					and no other team is affected.
				{:else}
					{agent.name}
					stops using {pending?.subagent.name}. The configuration is kept, and
					no other team is affected.
				{/if}
			</AlertDialog.Description>
		</AlertDialog.Header>
		{#if writeError}
			<p class="text-destructive text-sm">{writeError}</p>
		{/if}
		<AlertDialog.Footer>
			<AlertDialog.Cancel disabled={saving}>Cancel</AlertDialog.Cancel>
			<Button
				variant={pending?.action === 'remove' ? 'destructive' : 'default'}
				disabled={saving}
				onclick={() => void confirmChange()}
			>
				{pending?.action === 'remove' ? 'Remove' : 'Attach'}
			</Button>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>
