<script lang="ts">
	import { Pencil, RefreshCw, Trash2 } from '@lucide/svelte'
	import { SvelteMap, SvelteSet } from 'svelte/reactivity'
	import * as AlertDialog from '#components/ui/alert-dialog'
	import { Button } from '#components/ui/button'
	import * as Dialog from '#components/ui/dialog'
	import { Switch } from '#components/ui/switch'
	import {
		deleteMcpServer,
		getMcpToolDefinition,
		markMcpToolDefinitionViewed,
		refreshMcpServer,
		updateMcpServer
	} from '#lib/services/mcp'
	import { toggleTool } from '#lib/services/tools'
	import type { McpServer, McpToolDefinitionResponse } from '#lib/types/mcp'
	import type { Tool } from '#lib/types/tool'
	import { errorMessage } from '#lib/utils/errors'
	import { createToggleQueue } from '#lib/utils/toggle-queue.svelte'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'
	import McpServerDialog from '../../McpServerDialog.svelte'
	import type { PageData } from './$types'

	let { data }: { data: PageData } = $props()

	// Same optimistic per-row queue the unified listing used, scoped to
	// this server's tools: the saved map holds each row's confirmed
	// value until fresh data wins.
	let saved = new SvelteMap<string, boolean>()
	let toggleError = $state<string | null>(null)
	const queue = createToggleQueue<Tool>({
		apply: async (tool, enabled) => {
			const confirmed = await toggleTool(tool.id, { enabled })
			saved.set(tool.id, confirmed.enabled)
			// The sidebar's row derives from the layout's single fetch;
			// every mutation refreshes it.
			void invalidate('plugins:sidebar')
			return confirmed.enabled
		},
		persisted: (tool) => saved.get(tool.id) ?? tool.enabled,
		rowFor: (id) => data.tools.find((tool) => tool.id === id),
		onError: (message) => (toggleError = message)
	})

	// The server's own kill switch, same optimistic queue as the tool
	// rows: one debounced PATCH over the current row.
	let savedServers = new SvelteMap<string, boolean>()
	let serverToggleError = $state<string | null>(null)
	const serverQueue = createToggleQueue<McpServer>({
		apply: async (server, enabled) => {
			const { server: confirmed } = await updateMcpServer(server.id, {
				enabled
			})
			savedServers.set(server.id, confirmed.enabled)
			// The gate shows in the sidebar's dimming and on this page;
			// both derive from the layout's single fetch.
			void invalidate('plugins:sidebar')
			return confirmed.enabled
		},
		persisted: (server) => savedServers.get(server.id) ?? data.server.enabled,
		rowFor: (id) => (data.server.id === id ? data.server : undefined),
		onError: (message) => (serverToggleError = message)
	})

	let refreshing = $state(false)
	let actionError = $state<string | null>(null)
	let confirmDelete = $state(false)

	async function refresh(): Promise<void> {
		actionError = null
		refreshing = true
		try {
			await refreshMcpServer(data.server.id)
			// Rediscovery changes this page's tools and the sidebar's
			// tool counts — one fetch feeds both.
			await invalidate('plugins:sidebar')
		} catch (e) {
			actionError = errorMessage(e, 'Failed to refresh server')
		} finally {
			refreshing = false
		}
	}

	async function remove(): Promise<void> {
		actionError = null
		try {
			await deleteMcpServer(data.server.id)
			confirmDelete = false
			void invalidate('plugins:sidebar')
			await goto(resolve('/(app)/plugins'))
		} catch (e) {
			actionError = errorMessage(e, 'Failed to delete server')
		}
	}
	// The edit dialog re-uses the shared form; a save refreshes this
	// page and the sidebar's row, a cancel just closes.
	let editOpen = $state(false)
	function onsaved(): void {
		void invalidate('plugins:sidebar')
	}

	// Definition inspection: one dialog over the row that opened it. A
	// successful open marks the stored version viewed — the flag clears
	// without touching any switch — and a failed load leaves it flagged.
	let inspectTool = $state<Tool | null>(null)
	let inspect = $state<
		| { state: 'loading' }
		| { state: 'error'; message: string }
		| { state: 'loaded'; data: McpToolDefinitionResponse }
		| null
	>(null)
	const reviewedLocally = new SvelteSet<string>()

	// The flag folds the listing's changed mark with views the listing
	// has not caught up to yet; the markup renders it in lockstep.
	function definitionChanged(tool: Tool): boolean {
		return tool.definitionChanged && !reviewedLocally.has(tool.id)
	}

	// A fresh listing that flags a tool means a change landed after the
	// local view: the override must not mute it.
	$effect(() => {
		for (const tool of data.tools) {
			if (tool.definitionChanged) reviewedLocally.delete(tool.id)
		}
	})

	async function showDefinition(tool: Tool): Promise<void> {
		inspectTool = tool
		inspect = { state: 'loading' }
		try {
			const loaded = await getMcpToolDefinition(data.server.id, tool.id)
			inspect = { state: 'loaded', data: loaded }
			try {
				await markMcpToolDefinitionViewed(data.server.id, tool.id)
				reviewedLocally.add(tool.id)
			} catch {
				// The view was shown but not recorded: the flag stays,
				// and the next load says so.
			}
		} catch (e) {
			inspect = {
				state: 'error',
				message: errorMessage(e, 'Failed to load definition')
			}
		}
	}

	function closeInspect(): void {
		inspectTool = null
		inspect = null
	}

	// The stored definition is canonical single-line JSON; the dialog
	// reads it indented. A non-JSON body falls back to its raw text.
	function prettyDefinition(json: string): string {
		try {
			return JSON.stringify(JSON.parse(json), null, 2)
		} catch {
			return json
		}
	}
</script>

<svelte:head>
	<title>{data.server.name} — ava</title>
</svelte:head>

<div class="mx-auto max-w-[var(--content-max-width)] space-y-6 px-6 py-8">
	<header class="flex items-center justify-between gap-4 border-b pb-4">
		<h1 class="text-2xl font-semibold tracking-tight">{data.server.name}</h1>
		<div class="flex items-center gap-2">
			<Button
				variant="ghost"
				size="icon"
				aria-label={`Edit ${data.server.name}`}
				onclick={() => (editOpen = true)}
			>
				<Pencil class="size-4" />
			</Button>
			<Button
				variant="ghost"
				size="icon"
				aria-label={`Refresh ${data.server.name}`}
				disabled={refreshing}
				onclick={() => void refresh()}
			>
				<RefreshCw class="size-4 {refreshing ? 'animate-spin' : ''}" />
			</Button>
			<Button
				variant="ghost"
				size="icon"
				aria-label={`Delete ${data.server.name}`}
				class="text-destructive hover:text-destructive"
				onclick={() => (confirmDelete = true)}
			>
				<Trash2 class="size-4" />
			</Button>
			<Switch
				class="ml-2.5"
				aria-label={`Enable ${data.server.name} globally`}
				checked={serverQueue.displayed(data.server)}
				onCheckedChange={() => serverQueue.toggle(data.server)}
			/>
		</div>
	</header>
	{#if actionError}
		<p class="bg-destructive/10 text-destructive rounded-lg p-4">
			{actionError}
		</p>
	{/if}
	<section class="space-y-2">
		<h2 class="text-sm font-medium">
			Tools
			<span class="text-muted-foreground font-normal">
				({data.tools.length})
			</span>
		</h2>
		{#if data.toolsError}
			<p class="bg-destructive/10 text-destructive rounded-lg p-4">
				{data.toolsError}
			</p>
		{:else if data.tools.length === 0}
			<p class="text-muted-foreground text-sm">
				No tools discovered yet — refresh the server to look again.
			</p>
		{:else}
			<ul class="divide-border/20 divide-y">
				{#each data.tools as tool (tool.id)}
					<li class="flex items-start justify-between gap-4 py-3">
						<div class="min-w-0">
							<h3 class="text-sm font-semibold">{tool.name}</h3>
							{#if tool.description}
								<p
									class="text-muted-foreground truncate text-sm"
									title={tool.description}
								>
									{tool.description}
								</p>
							{/if}
							<button
								type="button"
								class={[
									'cursor-pointer text-xs hover:underline',
									definitionChanged(tool)
										? 'text-destructive'
										: 'text-muted-foreground'
								]}
								aria-label={`Show ${tool.name} definition${
									definitionChanged(tool) ? ' (changed since last viewed)' : ''
								}`}
								onclick={() => void showDefinition(tool)}
							>
								Show definition
								{#if definitionChanged(tool)}
									· changed
								{/if}
							</button>
						</div>
						<Switch
							aria-label={`Enable ${tool.name} globally`}
							checked={queue.displayed(tool)}
							onCheckedChange={() => queue.toggle(tool)}
						/>
					</li>
				{/each}
			</ul>
		{/if}
		{#if toggleError}
			<p class="bg-destructive/10 text-destructive rounded-lg p-4">
				{toggleError}
			</p>
		{/if}
		{#if serverToggleError}
			<p class="bg-destructive/10 text-destructive rounded-lg p-4">
				{serverToggleError}
			</p>
		{/if}
	</section>
</div>

<AlertDialog.Root bind:open={confirmDelete}>
	<AlertDialog.Content>
		<AlertDialog.Header>
			<AlertDialog.Title>Delete {data.server.name}?</AlertDialog.Title>
			<AlertDialog.Description>
				Its tools, and every agent's selection of those tools, are removed with
				it. This cannot be undone.
			</AlertDialog.Description>
		</AlertDialog.Header>
		<AlertDialog.Footer>
			<AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
			<AlertDialog.Action onclick={() => void remove()}>
				Delete server
			</AlertDialog.Action>
		</AlertDialog.Footer>
	</AlertDialog.Content>
</AlertDialog.Root>

<McpServerDialog bind:open={editOpen} server={data.server} {onsaved} />

<Dialog.Root
	open={inspectTool !== null}
	onOpenChange={(open) => {
		if (!open) closeInspect()
	}}
>
	<Dialog.Content class="max-h-[calc(100svh-4rem)] overflow-y-auto">
		<Dialog.Header>
			<Dialog.Title>{inspectTool?.name}</Dialog.Title>
			<Dialog.Description>
				The stored definition, exactly as the server advertised it.
			</Dialog.Description>
		</Dialog.Header>
		<div class="space-y-3">
			{#if inspect?.state === 'loading'}
				<p class="text-muted-foreground text-sm">Loading definition…</p>
			{:else if inspect?.state === 'error'}
				<p
					class="bg-destructive/10 text-destructive rounded-lg p-3 text-sm break-words"
				>
					{inspect.message}
				</p>
			{:else if inspect?.state === 'loaded' && inspectTool}
				{#if definitionChanged(inspectTool)}
					<p class="text-destructive text-xs">
						Changed since you last viewed it — reviewing changes nothing but
						this flag.
					</p>
				{/if}

				<pre
					class="bg-muted max-h-80 overflow-y-auto rounded-lg p-3 text-xs leading-relaxed break-all whitespace-pre-wrap"
				>{prettyDefinition(inspect.data.definitionJson)}</pre>
			{/if}
		</div>
	</Dialog.Content>
</Dialog.Root>
