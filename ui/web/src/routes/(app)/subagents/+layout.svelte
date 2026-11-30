<script lang="ts">
	import { Ellipsis, Plus, Search, Trash2 } from '@lucide/svelte'
	import type { Snippet } from 'svelte'
	import { SvelteSet } from 'svelte/reactivity'
	import AgentIcon from '#components/agent-icons/index.svelte'
	import * as AlertDialog from '#components/ui/alert-dialog'
	import {
		DropdownMenu,
		DropdownMenuContent,
		DropdownMenuItem,
		DropdownMenuTrigger
	} from '#components/ui/dropdown-menu'
	import * as Sidebar from '#components/ui/sidebar'
	import { deleteSubagent } from '#lib/services/subagent'
	import type { SubagentIdentity } from '#lib/types/agent'
	import { errorMessage } from '#lib/utils/errors'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'
	import { page } from '$app/state'
	import type { LayoutData } from './$types'

	let { data, children }: { data: LayoutData; children: Snippet } = $props()

	// The app sidebar rides collapsed while this view is mounted; AppSidebar
	// owns that shift (one route-keyed owner, shared with plugins).

	// Row actions report failures here; the sidebar is the one listing.
	let actionError = $state<string | null>(null)
	const busy = new SvelteSet<string>()
	// Deleting holds the subagent awaiting confirmation; the dialog's
	// open state is separate so Cancel/overlay close both clear.
	let deleting = $state<SubagentIdentity | null>(null)
	let confirmDelete = $state(false)
	// The input filters the listing below.
	let search = $state('')

	const filteredRows = $derived.by(() => {
		const needle = search.trim().toLowerCase()
		if (!needle) return data.subagents
		return data.subagents.filter((row) =>
			row.name.toLowerCase().includes(needle)
		)
	})

	const isOpenRow = (id: string): boolean =>
		page.route.id === '/(app)/subagents/[id]' && page.params.id === id

	function beginDelete(row: SubagentIdentity): void {
		deleting = row
		confirmDelete = true
	}

	async function remove(): Promise<void> {
		if (!deleting) return
		const row = deleting
		actionError = null
		busy.add(row.id)
		try {
			await deleteSubagent(row.id)
			deleting = null
			confirmDelete = false
			void invalidate('subagents:sidebar')
			// Deleting the open subagent would strand its page on a 404:
			// leave for the index.
			if (isOpenRow(row.id)) {
				void goto(resolve('/(app)/subagents'))
			}
		} catch (e) {
			actionError = errorMessage(e, 'Failed to delete subagent')
		} finally {
			busy.delete(row.id)
		}
	}
</script>

<Sidebar.Provider class="h-full">
	<div class="flex h-full w-full">
		<Sidebar.Root collapsible="none" class="border-border/50 border-e pt-3">
			<Sidebar.Content class="gap-1">
				<Sidebar.Group class="pb-0">
					<div class="relative">
						<Search
							class="text-muted-foreground pointer-events-none absolute start-2 top-1/2 size-4 -translate-y-1/2"
						/>
						<Sidebar.Input
							bind:value={search}
							type="search"
							placeholder="Search subagents…"
							aria-label="Search subagents"
							class="rounded-full ps-8"
						/>
					</div>
				</Sidebar.Group>
				<Sidebar.Separator />
				<Sidebar.Group class="min-h-0 flex-1 pt-0">
					<Sidebar.GroupLabel>Subagents</Sidebar.GroupLabel>
					<Sidebar.GroupContent class="flex min-h-0 flex-1 flex-col">
						<Sidebar.Menu class="max-h-full min-h-0 flex-1">
							<div class="min-h-0 overflow-y-auto">
								{#if data.subagentsError}
									<p class="text-destructive px-2 py-1 text-xs">
										{data.subagentsError}
									</p>
								{:else if data.subagents.length === 0}
									<p class="text-muted-foreground px-2 py-1 text-xs">
										No subagents yet.
									</p>
								{:else if filteredRows.length === 0}
									<p class="text-muted-foreground px-2 py-1 text-xs">
										No matches.
									</p>
								{:else}
									{#each filteredRows as row (row.id)}
										<Sidebar.MenuItem>
											<!-- The row opens the subagent's configuration page. -->
											<Sidebar.MenuButton
												isActive={isOpenRow(row.id)}
												tooltipContent={row.name}
											>
												{#snippet child({ props })}
													<a
														href={resolve('/(app)/subagents/[id]', {
															id: row.id
														})}
														{...props}
													>
														<AgentIcon name={row.icon} size={18} />
														<span class="truncate">{row.name}</span>
													</a>
												{/snippet}
											</Sidebar.MenuButton>
											<DropdownMenu>
												<Sidebar.MenuAction>
													{#snippet child({ props })}
														<DropdownMenuTrigger
															{...props}
															disabled={busy.has(row.id)}
															aria-label={`Actions for ${row.name}`}
														>
															<Ellipsis class="size-4" />
														</DropdownMenuTrigger>
													{/snippet}
												</Sidebar.MenuAction>
												<DropdownMenuContent
													side="right"
													align="start"
													class="w-44"
												>
													<DropdownMenuItem
														class="text-destructive focus:text-destructive"
														onclick={() => beginDelete(row)}
													>
														<Trash2 class="size-4" />
														Delete
													</DropdownMenuItem>
												</DropdownMenuContent>
											</DropdownMenu>
										</Sidebar.MenuItem>
									{/each}
								{/if}
							</div>
						</Sidebar.Menu>
						{#if actionError}
							<p class="text-destructive px-2 py-1 text-xs">{actionError}</p>
						{/if}
					</Sidebar.GroupContent>
				</Sidebar.Group>
			</Sidebar.Content>
			<Sidebar.Separator />
			<Sidebar.Footer>
				<Sidebar.Menu>
					<Sidebar.MenuItem>
						<Sidebar.MenuButton
							onclick={() => void goto(resolve('/(app)/subagents/new'))}
						>
							<Plus class="size-4" />
							<span class="font-medium">Add new subagent</span>
						</Sidebar.MenuButton>
					</Sidebar.MenuItem>
				</Sidebar.Menu>
			</Sidebar.Footer>
		</Sidebar.Root>
		<!-- min-w-0: the configuration form must clip inside the column,
		     never stretch the nested shell; the Inset owns the scroll so
		     the sidebar never rides along. -->
		<Sidebar.Inset class="min-h-0 min-w-0 overflow-y-auto">
			{@render children()}
		</Sidebar.Inset>
	</div>
</Sidebar.Provider>

<AlertDialog.Root bind:open={confirmDelete}>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Delete {deleting?.name}?</AlertDialog.Title>
			<AlertDialog.Description>
				The configuration is removed for every agent that uses it. This cannot
				be undone.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel onclick={() => (deleting = null)}
				>Cancel</AlertDialog.Cancel
			>
			<AlertDialog.Action onclick={() => void remove()}>
				Delete subagent
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>
