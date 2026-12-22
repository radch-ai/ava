<script lang="ts">
	import { ChevronRight } from '@lucide/svelte'
	import { SvelteMap } from 'svelte/reactivity'
	import { Button } from '#components/ui/button'
	import {
		Collapsible,
		CollapsibleContent,
		CollapsibleTrigger
	} from '#components/ui/collapsible'
	import { Switch } from '#components/ui/switch'
	import { FIELD_CONFIGS } from '#lib/types/agent'
	import type {
		AgentMcpPreference,
		AgentTool,
		ToolOwnerOperations
	} from '#lib/types/tool'
	import { errorMessage } from '#lib/utils/errors'
	import { createToggleQueue } from '#lib/utils/toggle-queue.svelte'
	import { resolve } from '$app/paths'
	import ConfigTextField from './ConfigTextField.svelte'

	// Undefined ownerId = the owner is not created yet (the creation
	// pages): the list has nothing to fetch, only the placeholder.
	// operations is the owner-bound transport: the panel renders the
	// same listing, gates and live writes for an agent or a subagent.
	interface Props {
		ownerId?: string
		/** What the owner is called in the create-first placeholder */
		ownerNoun?: string
		operations: ToolOwnerOperations
		value: string
		onchange: (value: string) => void
	}

	let {
		ownerId,
		ownerNoun = 'agent',
		operations,
		value,
		onchange
	}: Props = $props()

	// The tool list refetches on every panel open: global switches and
	// server state change on the Plugins page, so a cache would need
	// invalidation from there for a handful of rows.
	let tools = $state<AgentTool[]>([])
	// The listing's server rows carry everything this panel renders
	// about an owning server — the gate state rides the row — so no
	// second fetch or parallel gate map exists.
	let servers = $state<AgentMcpPreference[]>([])
	let isLoading = $state(false)
	let loadError = $state<string | null>(null)
	let fetchOwner: string | undefined

	// Where a global blocker is managed: the entity's own Plugins page —
	// a server's page owns its switch and tools, a built-in's page owns
	// the tool's global switch.
	function manageServerUrl(serverId: string): string {
		return resolve('/(app)/plugins/installed/[kind]/[id]', {
			kind: 'mcp',
			id: serverId
		})
	}

	function adoptListing(
		rows: AgentTool[],
		gateRows: AgentMcpPreference[]
	): void {
		tools = rows
		servers = gateRows
		// The switch means "available to this agent": inherited unless the
		// agent holds an explicit opt-out.
		saved.clear()
		for (const row of rows) {
			saved.set(row.id, !row.locallyDisabled)
		}
		queue.prune((rowId) => rows.some((row) => row.id === rowId))
		serverQueue.prune((serverId) =>
			gateRows.some((server) => server.serverId === serverId)
		)
	}

	$effect(() => {
		const id = ownerId
		fetchOwner = id
		tools = []
		servers = []
		loadError = null
		if (!id) return
		isLoading = true
		operations
			.getTools(id)
			.then((listing) => {
				if (fetchOwner !== id) return
				adoptListing(listing.tools, listing.servers)
			})
			.catch((error: unknown) => {
				if (fetchOwner !== id) return
				loadError = errorMessage(error, 'Failed to load tools')
			})
			.finally(() => {
				if (fetchOwner === id) isLoading = false
			})
	})

	// Saved is the persisted availability per row; the shared queue holds
	// a desired flip while its request is debounced or in flight.
	let saved = new SvelteMap<string, boolean>()
	// A gate-on server's section open state: the header's manage helper
	// for globally blocked tools rides on it — the user only needs the
	// link while the blocked rows are in view.
	let openServers = new SvelteMap<string, boolean>()
	let actionError = $state<string | null>(null)

	const queue = createToggleQueue<AgentTool>({
		apply: async (tool, enabled) => {
			if (!ownerId) return !tool.locallyDisabled
			const id = ownerId
			const listing = await operations.toggleTool(id, tool.id, { enabled })
			const row = listing.tools.find((item) => item.id === tool.id) ?? tool
			// The response is the refreshed listing: adopt it so every row —
			// not just this one — matches the server's truth.
			if (fetchOwner === id) adoptListing(listing.tools, listing.servers)
			return !row.locallyDisabled
		},
		persisted: (tool) => saved.get(tool.id) ?? !tool.locallyDisabled,
		rowFor: (rowId) => tools.find((row) => row.id === rowId),
		onError: (message) => (actionError = message)
	})

	// Server gates: the gate decides whether this agent uses the server's
	// globally enabled tools; it never seeds or revokes a per-tool choice.
	// The response is the refreshed listing, so one round-trip re-renders
	// everything. The queue keys rows by id, and a preference is
	// identified by its serverId, so the adapter is a pure view over
	// the stored listing — no second state to reset.
	const serverQueue = createToggleQueue<{
		id: string
		server: AgentMcpPreference
	}>({
		apply: async ({ server }, enabled) => {
			if (!ownerId) return false
			const id = ownerId
			const listing = await operations.toggleMcp(id, server.serverId, {
				enabled
			})
			if (fetchOwner !== id) return enabled
			adoptListing(listing.tools, listing.servers)
			const confirmed = listing.servers.find(
				(gate) => gate.serverId === server.serverId
			)
			return confirmed?.agentEnabled ?? enabled
		},
		persisted: ({ server }) => server.agentEnabled,
		rowFor: (serverId) =>
			servers
				.map((server) => ({ id: server.serverId, server }))
				.find((row) => row.id === serverId),
		onError: (message) => (actionError = message)
	})

	// A pending target flushes when the panel closes instead of dying
	// with its timer.
	$effect(() => () => queue.teardown())
	$effect(() => () => serverQueue.teardown())

	// ---- rendered rows ---------------------------------------------

	/** One rendered row: id, name, badges. */
	interface Row {
		id: string
		name: string
		badges?: string[]
	}

	/** One switch: render value, busy/blocked state, and whether it dims. */
	interface ToggleState {
		checked: boolean
		disabled: boolean
		dimmed?: boolean
	}

	/** One status line: what the row is blocked by, not why it was toggled. */
	interface Status {
		/** "paused" (catalog rejected), "globally-disabled" (a built-in's
		 *  global switch), "server-disabled" (the owning server's global
		 *  switch). The last two are managed elsewhere. */
		kind: 'paused' | 'globally-disabled' | 'server-disabled'
		text: string
		/** Where the blocker is managed: the entity's own Plugins page. */
		manageUrl: string
	}

	interface ToolEntry {
		row: Row
		state: ToggleState
		label: string
		ontoggle: () => void
		status?: Status
	}

	interface ServerEntry {
		row: Row
		toolCount: number
		/** Present when the server needs attention beyond its switch. */
		status?: Status
		state: ToggleState
		label: string
		ontoggle: () => void
		tools: ToolEntry[]
	}

	type Entry =
		| { kind: 'tool'; entry: ToolEntry }
		| { kind: 'server'; entry: ServerEntry }

	/**
	 * Split a flat catalog into builtins and per-server buckets,
	 * preserving order — the grouping the list below renders.
	 */
	function groupTools<T extends { kind?: string; serverId?: string | null }>(
		tools: T[]
	): { builtins: T[]; byServer: Map<string, T[]> } {
		const builtins: T[] = []
		const byServer = new Map<string, T[]>()
		for (const tool of tools) {
			if (tool.kind === 'mcp' && tool.serverId) {
				const list = byServer.get(tool.serverId) ?? []
				list.push(tool)
				byServer.set(tool.serverId, list)
			} else {
				builtins.push(tool)
			}
		}
		return { builtins, byServer }
	}
	// A global blocker is not the agent's choice: it renders as one
	// label on the server row — the page that owns the switch. The
	// server's own blockers always show; blocked tools add theirs only
	// while their section is open (see openServers).
	function serverStatus(server: AgentMcpPreference): Status | undefined {
		if (!server.serverEnabled) {
			return {
				kind: 'server-disabled',
				text: 'Server disabled globally — Manage in Plugins',
				manageUrl: manageServerUrl(server.serverId)
			}
		}
		if (server.catalogState === 'paused') {
			return {
				kind: 'paused',
				text: 'Unavailable globally — Manage in Plugins',
				manageUrl: manageServerUrl(server.serverId)
			}
		}
		return undefined
	}

	function toolStatus(
		tool: AgentTool,
		server: AgentMcpPreference | undefined
	): Status | undefined {
		// Nested rows never repeat a manage helper — dim and the badge
		// say blocked, and the owning server's row is the single manage
		// entry for everything under it. A standalone tool (a builtin,
		// no server row above it) carries its own helper.
		if (server || tool.globalEnabled) return undefined
		return {
			kind: 'globally-disabled',
			text: 'Disabled globally — Manage in Plugins',
			manageUrl: resolve('/(app)/plugins/installed/[kind]/[id]', {
				kind: 'builtin',
				id: tool.id
			})
		}
	}

	function toolEntry(
		tool: AgentTool,
		server: AgentMcpPreference | undefined,
		dimmed: boolean
	): ToolEntry {
		return {
			row: {
				id: tool.id,
				name: tool.name,
				badges: tool.globalEnabled ? [] : ['Disabled globally']
			},
			state: {
				// A blocked tool renders off: the agent's own switch cannot
				// overcome a global one.
				checked: dimmed ? false : queue.displayed(tool),
				disabled: dimmed || queue.flushing.has(tool.id),
				dimmed
			},
			label: `Enable ${tool.name} for this agent`,
			ontoggle: () => queue.toggle(tool),
			status: toolStatus(tool, server)
		}
	}

	// Same list as the Plugins page through this builder — a server's
	// connection is edited globally, not per agent.
	// A server disabled globally, or a paused catalog, is inert here too:
	// the gate renders off and inert (its saved state is untouched), so
	// the agent page can never show a dead server as active.
	function serverGlobally(server: AgentMcpPreference): boolean {
		return server.serverEnabled && server.catalogState === 'active'
	}

	const grouped = $derived(groupTools(tools))

	const entries = $derived.by(() => {
		const rows: Entry[] = grouped.builtins.map((tool) => ({
			kind: 'tool' as const,
			entry: toolEntry(tool, undefined, !tool.globalEnabled)
		}))
		for (const server of servers) {
			const gateOn = serverQueue.displayed({ id: server.serverId, server })
			const globally = serverGlobally(server)
			const nested = grouped.byServer.get(server.serverId) ?? []
			rows.push({
				kind: 'server',
				entry: {
					row: {
						id: server.serverId,
						name: server.name,
						badges: server.serverEnabled ? [] : ['Disabled globally']
					},
					toolCount: nested.length,
					status:
						serverStatus(server) ??
						(gateOn &&
						openServers.get(server.serverId) === true &&
						nested.some((tool) => !tool.globalEnabled)
							? {
									kind: 'globally-disabled',
									text: 'Tools disabled globally — Manage in Plugins',
									manageUrl: manageServerUrl(server.serverId)
								}
							: undefined),
					state: {
						checked: gateOn && globally,
						disabled: !globally || serverQueue.flushing.has(server.serverId),
						dimmed: !globally
					},
					label: `Enable ${server.name} for this agent`,
					ontoggle: () => serverQueue.toggle({ id: server.serverId, server }),
					tools: nested.map((tool) =>
						toolEntry(tool, server, !gateOn || !tool.globalEnabled || !globally)
					)
				}
			})
		}
		return rows
	})

	// A section whose trigger is gone (gate off or server dead) collapses;
	// forgetting its open state keeps a later re-enable from silently
	// re-expanding it.
	$effect(() => {
		for (const item of entries) {
			if (item.kind === 'server' && !item.entry.state.checked) {
				openServers.delete(item.entry.row.id)
			}
		}
	})
</script>

<div class="space-y-6">
	<ConfigTextField {value} config={FIELD_CONFIGS.toolsContext} {onchange} />

	{#if ownerId === undefined}
		<p class="text-muted-foreground text-sm">
			Create the {ownerNoun} first, then manage tools
		</p>
	{:else if isLoading}
		<p class="text-muted-foreground text-sm">Loading tools…</p>
	{:else if loadError}
		<p class="text-destructive text-sm">{loadError}</p>
	{:else}
		<section class="space-y-2">
			<div class="flex items-center justify-between gap-4">
				<p class="text-muted-foreground text-sm">
					Tool access saves immediately — it is not part of Save/Cancel.
				</p>
				<Button
					variant="link"
					href={resolve('/(app)/plugins/catalog')}
					class="h-auto shrink-0 p-0 text-sm"
				>
					Manage Plugins
				</Button>
			</div>
			{#if actionError}
				<p class="text-destructive text-sm">{actionError}</p>
			{/if}

			{#snippet statusLine(status: Status)}
				<p
					class="text-xs {status.kind === 'paused'
						? 'text-amber-600'
						: 'text-muted-foreground'}"
				>
					<Button
						variant="link"
						href={status.manageUrl}
						class="h-auto p-0 text-xs"
					>
						{status.text}
					</Button>
				</p>
			{/snippet}

			<div class="divide-y rounded-lg border">
				{#each entries as item (item.entry.row.id)}
					{#if item.kind === 'tool'}
						{@const tool = item.entry}
						<div
							class="hover:bg-muted/40 flex items-center justify-between gap-4 px-3 py-2.5 transition-colors"
						>
							<div class="min-w-0 flex-1 space-y-1.5">
								<div
									class="flex flex-wrap items-center gap-2 {tool.state.dimmed
										? 'opacity-60'
										: ''}"
								>
									<h3 class="text-sm font-semibold">{tool.row.name}</h3>
									{#each tool.row.badges ?? [] as badge (badge)}
										<span
											class="bg-muted text-muted-foreground rounded-full px-2 py-0.5 text-xs font-medium"
										>
											{badge}
										</span>
									{/each}
								</div>
								{#if tool.status}
									{@render statusLine(tool.status)}
								{/if}
							</div>
							<Switch
								id="tool-{tool.row.id}"
								aria-label={tool.label}
								checked={tool.state.checked}
								disabled={tool.state.disabled}
								onCheckedChange={() => tool.ontoggle()}
							/>
						</div>
					{:else}
						{@const server = item.entry}
						<div>
							<Collapsible
								open={openServers.get(server.row.id) ?? false}
								onOpenChange={(open: boolean) =>
									openServers.set(server.row.id, open)}
							>
								<div
									class="hover:bg-muted/40 flex items-center justify-between gap-4 px-3 py-2.5 transition-colors"
								>
									<div class="min-w-0 flex-1 space-y-1.5">
										<div
											class="flex flex-wrap items-center gap-2 {server.state
												.dimmed
												? 'opacity-60'
												: ''}"
										>
											{#if server.state.checked}
												<CollapsibleTrigger
													class="group flex items-center gap-2 text-left"
												>
													<ChevronRight
														class="text-muted-foreground size-4 transition-transform group-data-[state=open]:rotate-90"
													/>
													<h3 class="text-sm font-semibold">
														{server.row.name}
													</h3>
												</CollapsibleTrigger>
											{:else}
												<!-- Gate off: the section collapses and its rows
												hide, so the name is plain text — not a
												hidden toggle that re-expands on re-enable. -->
												<h3 class="text-sm font-semibold">
													{server.row.name}
												</h3>
											{/if}
											<span
												class="bg-muted text-muted-foreground rounded-full px-2 py-0.5 text-xs font-medium"
											>
												MCP
											</span>
											<span class="text-muted-foreground text-xs">
												{server.toolCount}
												{server.toolCount === 1 ? 'tool' : 'tools'}
											</span>
											{#each server.row.badges ?? [] as badge (badge)}
												<span
													class="bg-muted text-muted-foreground rounded-full px-2 py-0.5 text-xs font-medium"
												>
													{badge}
												</span>
											{/each}
										</div>
										{#if server.status}
											{@render statusLine(server.status)}
										{/if}
									</div>
									<Switch
										id="server-{server.row.id}"
										aria-label={server.label}
										checked={server.state.checked}
										disabled={server.state.disabled}
										onCheckedChange={() => server.ontoggle()}
									/>
								</div>
								<CollapsibleContent>
									<div class="bg-muted/20 divide-y border-t">
										{#each server.tools as tool (tool.row.id)}
											<div
												class="hover:bg-muted/40 flex items-center justify-between gap-4 py-2 pr-3 pl-8 transition-colors {tool
													.state.dimmed
													? 'opacity-60'
													: ''}"
											>
												<div class="min-w-0 flex-1 space-y-1">
													<div class="flex flex-wrap items-center gap-2">
														<h4 class="text-sm font-medium">
															{tool.row.name}
														</h4>
														{#each tool.row.badges ?? [] as badge (badge)}
															<span
																class="bg-muted text-muted-foreground rounded-full px-2 py-0.5 text-xs font-medium"
															>
																{badge}
															</span>
														{/each}
													</div>
													{#if tool.status}
														{@render statusLine(tool.status)}
													{/if}
												</div>
												<Switch
													id="nested-tool-{tool.row.id}"
													aria-label={tool.label}
													checked={tool.state.checked}
													disabled={tool.state.disabled}
													onCheckedChange={() => tool.ontoggle()}
												/>
											</div>
										{:else}
											<p class="text-muted-foreground px-8 py-3 text-sm">
												No tools discovered yet.
											</p>
										{/each}
									</div>
								</CollapsibleContent>
							</Collapsible>
						</div>
					{/if}
				{:else}
					<p class="text-muted-foreground p-4 text-sm">No tools available.</p>
				{/each}
			</div>
		</section>
	{/if}
</div>
