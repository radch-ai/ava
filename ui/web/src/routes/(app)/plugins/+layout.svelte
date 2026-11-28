<script lang="ts">
	import {
		Ellipsis,
		Plus,
		Power,
		Puzzle,
		Search,
		Server,
		Sparkles,
		Trash2
	} from '@lucide/svelte'
	import type { Snippet } from 'svelte'
	import { SvelteSet } from 'svelte/reactivity'
	import * as AlertDialog from '#components/ui/alert-dialog'
	import {
		DropdownMenu,
		DropdownMenuContent,
		DropdownMenuItem,
		DropdownMenuTrigger
	} from '#components/ui/dropdown-menu'
	import * as Sidebar from '#components/ui/sidebar'
	import { deleteMcpServer, updateMcpServer } from '#lib/services/mcp'
	import { toggleTool } from '#lib/services/tools'
	import type { McpServer } from '#lib/types/mcp'
	import type { Tool } from '#lib/types/tool'
	import { errorMessage } from '#lib/utils/errors'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'
	import { page } from '$app/state'
	import type { LayoutData } from './$types'
	import McpServerDialog from './McpServerDialog.svelte'

	let { data, children }: { data: LayoutData; children: Snippet } = $props()

	// This layout's component sits inside the app shell's provider, so
	// useSidebar() here resolves the *app* sidebar. While the plugins
	// view is mounted it collapses to its icon rail so this view's own
	// sidebar fits beside it — an in-memory shift only, captured once
	// on entry and undone on leave: the persisted state is never
	// touched and a manual re-expand mid-view is not fought.
	const app = Sidebar.useSidebar()
	const collapseAppSidebar = !app.isMobile && app.open
	if (collapseAppSidebar) app.setOpen(false)
	$effect(() => () => {
		if (collapseAppSidebar) app.setOpen(true)
	})
	// The footer's Add button opens the dialog in place; a saved
	// server joins the sidebar's listing.
	let addOpen = $state(false)
	// Row actions report failures here; the sidebar is the one listing.
	let actionError = $state<string | null>(null)
	let busy = new SvelteSet<string>()
	// Deleting holds the server awaiting confirmation; the dialog's
	// open state is separate so Cancel/overlay close both clear.
	let deleting = $state<McpServer | null>(null)
	let confirmDelete = $state(false)
	// The pill filters only the Installed list below.
	let search = $state('')

	// One row shape for both kinds. Rendering is uniform — same link,
	// same dimming, same Enable/Disable; Delete is the only
	// kind-visible difference.
	type PluginRow = {
		id: string
		name: string
		enabled: boolean
		isMcp: boolean
		href: string
		server?: McpServer
		tool?: Tool
	}
	const rows = $derived(
		data.servers
			.map(
				(server): PluginRow => ({
					id: server.id,
					name: server.name,
					enabled: server.enabled,
					isMcp: true,
					href: resolve('/(app)/plugins/mcp/[id]', { id: server.id }),
					server
				})
			)
			.concat(
				data.tools
					.filter((tool) => tool.kind === 'builtin')
					.map(
						(tool): PluginRow => ({
							id: tool.id,
							name: tool.name,
							enabled: tool.enabled,
							isMcp: false,
							href: resolve('/(app)/plugins/builtin/[id]', { id: tool.id }),
							tool
						})
					)
			)
	)
	const filteredRows = $derived.by(() => {
		const needle = search.trim().toLowerCase()
		if (!needle) return rows
		return rows.filter((row) => row.name.toLowerCase().includes(needle))
	})

	async function toggleEnabled(row: PluginRow): Promise<void> {
		actionError = null
		busy.add(row.id)
		try {
			if (row.isMcp) {
				await updateMcpServer(row.id, { enabled: !row.enabled })
			} else {
				await toggleTool(row.id, { enabled: !row.enabled })
			}
		} catch (e) {
			actionError = errorMessage(
				e,
				row.isMcp ? 'Failed to update server' : 'Failed to update tool'
			)
		} finally {
			busy.delete(row.id)
			void invalidate('plugins:sidebar')
		}
	}

	function beginDelete(row: PluginRow): void {
		deleting = row.server ?? null
		confirmDelete = true
	}

	async function remove(): Promise<void> {
		if (!deleting) return
		const server = deleting
		actionError = null
		try {
			await deleteMcpServer(server.id)
			deleting = null
			confirmDelete = false
			void invalidate('plugins:sidebar')
			// Deleting the open server would strand its page on a 404:
			// leave for the index.
			if (
				page.route.id === '/(app)/plugins/mcp/[id]' &&
				page.params.id === server.id
			) {
				void goto(resolve('/(app)/plugins'))
			}
		} catch (e) {
			actionError = errorMessage(e, 'Failed to delete server')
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
							placeholder="Search installed…"
							aria-label="Search installed"
							class="rounded-full ps-8"
						/>
					</div>
				</Sidebar.Group>
				<Sidebar.Group class="pb-0">
					<Sidebar.Menu>
						<!-- Plugins is wired to the plugins index: the back
					     target from the detail pages. Skills waits for
					     its own page. -->
						<Sidebar.MenuItem>
							<Sidebar.MenuButton isActive={page.route.id === '/(app)/plugins'}>
								{#snippet child({ props })}
									<a href={resolve('/(app)/plugins')} {...props}>
										<Puzzle class="size-4" />
										<span class="font-medium">Plugins</span>
									</a>
								{/snippet}
							</Sidebar.MenuButton>
						</Sidebar.MenuItem>
						<Sidebar.MenuItem>
							<Sidebar.MenuButton>
								<Sparkles class="size-4" />
								<span class="font-medium">Skills</span>
							</Sidebar.MenuButton>
						</Sidebar.MenuItem>
					</Sidebar.Menu>
				</Sidebar.Group>
				<Sidebar.Separator />
				<Sidebar.Group class="min-h-0 flex-1 pt-0">
					<Sidebar.GroupLabel>Installed</Sidebar.GroupLabel>
					<Sidebar.GroupContent class="flex min-h-0 flex-1 flex-col">
						<Sidebar.Menu class="max-h-full min-h-0 flex-1">
							<div class="min-h-0 overflow-y-auto">
								{#if data.serversError}
									<p class="text-destructive px-2 py-1 text-xs">
										{data.serversError}
									</p>
								{:else if data.toolsError}
									<p class="text-destructive px-2 py-1 text-xs">
										{data.toolsError}
									</p>
								{:else if rows.length === 0}
									<p class="text-muted-foreground px-2 py-1 text-xs">
										Nothing installed yet.
									</p>
								{:else if filteredRows.length === 0}
									<p class="text-muted-foreground px-2 py-1 text-xs">
										No matches.
									</p>
								{:else}
									{#each filteredRows as row (row.id)}
										<Sidebar.MenuItem>
											<!-- The row opens the plugin's page: a server's
											     form and tools, a builtin's own row. -->
											<Sidebar.MenuButton
												class={row.enabled ? '' : 'opacity-60'}
												isActive={(page.route.id ===
													'/(app)/plugins/mcp/[id]' ||
													page.route.id === '/(app)/plugins/builtin/[id]') &&
													page.params.id === row.id}
												tooltipContent={row.name}
											>
												{#snippet child({ props })}
													<a href={row.href} {...props}>
														<Server class="size-4" />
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
														onclick={() => void toggleEnabled(row)}
													>
														<Power class="size-4" />
														{row.enabled ? 'Disable' : 'Enable'}
													</DropdownMenuItem>
													{#if row.isMcp}
														<DropdownMenuItem
															class="text-destructive focus:text-destructive"
															onclick={() => beginDelete(row)}
														>
															<Trash2 class="size-4" />
															Delete
														</DropdownMenuItem>
													{/if}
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
						<Sidebar.MenuButton onclick={() => (addOpen = true)}>
							<Plus class="size-4" />
							<span class="font-medium">Add MCP server</span>
						</Sidebar.MenuButton>
					</Sidebar.MenuItem>
				</Sidebar.Menu>
			</Sidebar.Footer>
		</Sidebar.Root>
		<!-- min-w-0: long tool descriptions must clip inside the column,
		     never stretch the nested shell; the Inset owns the scroll so
		     the sidebar never rides along (the app sidebar is fixed; the
		     none-collapsible Root is not). -->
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
				Its tools, and every agent's selection of those tools, are removed with
				it. This cannot be undone.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel onclick={() => (deleting = null)}
				>Cancel</AlertDialog.Cancel
			>
			<AlertDialog.Action onclick={() => void remove()}>
				Delete server
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<McpServerDialog
	bind:open={addOpen}
	onsaved={() => void invalidate('plugins:sidebar')}
/>
