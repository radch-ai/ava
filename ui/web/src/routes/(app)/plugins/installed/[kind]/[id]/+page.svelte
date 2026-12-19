<script lang="ts">
	import {
		LoaderCircle,
		Pencil,
		RefreshCw,
		Trash2,
		TriangleAlert
	} from '@lucide/svelte'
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
	import {
		type OAuthNotice as Notice,
		oauthReturnNotice
	} from '#lib/services/oauth'
	import { toggleTool } from '#lib/services/tools'
	import type {
		McpServer,
		McpServerWithToolsResponse,
		McpToolDefinitionResponse
	} from '#lib/types/mcp'
	import type { OAuthClientSetup } from '#lib/types/oauth'
	import type { Tool } from '#lib/types/tool'
	import { errorMessage } from '#lib/utils/errors'
	import { createToggleQueue } from '#lib/utils/toggle-queue.svelte'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'
	import { page } from '$app/state'
	import DescriptionSection from '../../../detail/DescriptionSection.svelte'
	import DetailShell from '../../../detail/DetailShell.svelte'
	import InfoGrid from '../../../detail/InfoGrid.svelte'
	import InstructionsSection from '../../../detail/InstructionsSection.svelte'
	import PluginHeader from '../../../detail/PluginHeader.svelte'
	import SkippedToolsSection from '../../../detail/SkippedToolsSection.svelte'
	import ToolsSection from '../../../detail/ToolsSection.svelte'
	import McpServerDialog from '../../../McpServerDialog.svelte'
	import OAuthNotice from '../../../OAuthNotice.svelte'
	import OAuthSetupDialog from '../../../OAuthSetupDialog.svelte'
	import { connectOAuth } from '../../../oauth-flow'
	import type { PageData } from './$types'

	let { data }: { data: PageData } = $props()

	// One merged installed page, two kinds: the load fetched exactly one
	// row for the kind the URL names, and everything below is either an
	// action or the rendering of that data — nothing fetches its first
	// view here.
	let rows = $derived(data.kind === 'mcp' ? data.tools : [data.tool])
	let pageName = $derived(
		data.kind === 'mcp' ? data.server.name : data.tool.name
	)
	let mcpServer = $derived(data.kind === 'mcp' ? data.server : null)

	// The optimistic per-row queue both kinds share: the saved map holds
	// each row's confirmed value until fresh data wins.
	let saved = new SvelteMap<string, boolean>()
	let toggleError = $state<string | null>(null)
	const queue = createToggleQueue<Tool>({
		apply: async (tool, enabled) => {
			const confirmed = await toggleTool(tool.id, { enabled })
			saved.set(tool.id, confirmed.enabled)
			// The page is the only scope carrying MCP tool rows; a
			// built-in's switch also shows in the sidebar listing.
			void invalidate('plugins:page')
			if (data.kind === 'builtin') void invalidate('plugins:sidebar')
			return confirmed.enabled
		},
		persisted: (tool) => saved.get(tool.id) ?? tool.enabled,
		rowFor: (id) => rows.find((tool) => tool.id === id),
		onError: (message) => (toggleError = message)
	})

	// The server's own kill switch (MCP only): it has its own section
	// above the tools and gates the sidebar row, so both scopes refresh.
	let savedServers = new SvelteMap<string, boolean>()
	let serverToggleError = $state<string | null>(null)
	const serverQueue = createToggleQueue<McpServer>({
		apply: async (server, enabled) => {
			const { server: confirmed } = await updateMcpServer(server.id, {
				enabled
			})
			savedServers.set(server.id, confirmed.enabled)
			void invalidate('plugins:page')
			void invalidate('plugins:sidebar')
			return confirmed.enabled
		},
		persisted: (server) => savedServers.get(server.id) ?? server.enabled,
		rowFor: (id) => (mcpServer?.id === id ? mcpServer : undefined),
		onError: (message) => (serverToggleError = message)
	})

	let refreshing = $state(false)
	let actionError = $state<string | null>(null)
	let confirmDelete = $state(false)
	let editOpen = $state(false)

	// Sign-in outcome: a callback return rides the URL (so any navigation
	// drops it); a prepare/start failure that never left the page sets the
	// local copy until the next attempt replaces it.
	let localNotice = $state<Notice | null>(null)
	let returned = $derived(oauthReturnNotice(page.url, mcpServer?.name ?? ''))
	let notice = $derived(localNotice ?? returned)
	let setup = $state<OAuthClientSetup | null>(null)
	let setupAttempt = $state('')
	let setupOpen = $state(false)
	let connecting = $state(false)

	// The route instance is reused across sibling installed pages: state
	// from one plugin must never paint on the next (or on a built-in).
	let pluginKey = $derived(
		data.kind === 'mcp' ? `mcp:${data.server.id}` : `builtin:${data.tool.id}`
	)
	let lastPluginKey = ''
	$effect.pre(() => {
		const key = pluginKey
		if (lastPluginKey && key !== lastPluginKey) {
			localNotice = null
			setup = null
			setupAttempt = ''
			setupOpen = false
			connecting = false
		}
		lastPluginKey = key
	})

	async function connect(): Promise<void> {
		if (!mcpServer || connecting) return
		const serverId = mcpServer.id
		// A resolution that lands after the user moved on belongs to the
		// page that started it, never to the one now shown.
		const current = () => mcpServer?.id === serverId
		connecting = true
		localNotice = null
		try {
			await connectOAuth(
				{ serverId },
				{
					returnTo: page.url.pathname,
					name: mcpServer.name,
					onSetup: (next, attemptId) => {
						if (!current()) return
						setup = next
						setupAttempt = attemptId
						setupOpen = true
					},
					onNotice: (next) => {
						if (current()) localNotice = next
					},
					mayProceed: current
				}
			)
		} finally {
			if (current()) connecting = false
		}
	}

	// The installation-time catalog snapshot is MCP-only and optional: a
	// manual or legacy server shows only facts it actually has, never
	// guessed identity. The local row's name and connection stay
	// authoritative.
	let snapshot = $derived(mcpServer?.catalog)
	let canonicalName = $derived(snapshot?.name ?? '')
	let namespace = $derived(
		canonicalName.includes('/')
			? canonicalName.slice(0, canonicalName.indexOf('/'))
			: ''
	)
	let description = $derived(
		data.kind === 'builtin'
			? (data.tool.description ?? '')
			: (data.server.catalog?.description ?? '')
	)
	let infoRows = $derived.by(() => {
		if (!mcpServer) return [{ label: 'Type', value: 'Built-in' }]
		return [
			{ label: 'Type', value: 'MCP server' },
			{ label: 'Transport', value: mcpServer.transport },
			{ label: 'Registry name', value: canonicalName },
			{ label: 'Publisher namespace', value: namespace },
			{ label: 'Catalog version', value: snapshot?.version ?? '' },
			{ label: 'Source', href: snapshot?.repositoryUrl ?? '' },
			{ label: 'Website', href: snapshot?.websiteUrl ?? '' }
		]
	})

	async function refresh(): Promise<void> {
		if (!mcpServer) return
		actionError = null
		refreshing = true
		try {
			await refreshMcpServer(mcpServer.id)
			// Rediscovery replaces this page's tool rows; the lean
			// sidebar carries no tool facts, so it stays untouched.
			void invalidate('plugins:page')
		} catch (e) {
			actionError = errorMessage(e, 'Failed to refresh server')
			// A rejected refresh pauses the catalog: reload so the pause
			// notice and its cause stand beside the banner.
			void invalidate('plugins:page')
		} finally {
			refreshing = false
		}
	}

	async function remove(): Promise<void> {
		if (!mcpServer) return
		actionError = null
		try {
			await deleteMcpServer(mcpServer.id)
			confirmDelete = false
			void invalidate('plugins:sidebar')
			await goto(resolve('/(app)/plugins/catalog'))
		} catch (e) {
			actionError = errorMessage(e, 'Failed to delete server')
		}
	}

	// The edit dialog re-uses the shared form, but of the sidebar's lean
	// facts it can change only the name; a config-only save (URL,
	// timeout, transport) touches nothing the sidebar renders.
	function onsaved(result?: McpServerWithToolsResponse): void {
		void invalidate('plugins:page')
		const renamed =
			result === undefined ||
			(data.kind === 'mcp' && result.server.name !== data.server.name)
		if (renamed) void invalidate('plugins:sidebar')
	}

	// Definition inspection (MCP only): one dialog over the row that
	// opened it. A successful open marks the stored version viewed — the
	// flag clears without touching any switch — and a failed load leaves
	// it flagged.
	let inspectTool = $state<Tool | null>(null)
	let inspect = $state<
		| { state: 'loading' }
		| { state: 'error'; message: string }
		| { state: 'loaded'; data: McpToolDefinitionResponse }
		| null
	>(null)
	const reviewedLocally = new SvelteSet<string>()

	// The flag folds fresh data's changed mark with views the load has
	// not caught up to yet; the markup renders it in lockstep.
	function definitionChanged(tool: Tool): boolean {
		return tool.definitionChanged && !reviewedLocally.has(tool.id)
	}

	$effect(() => {
		for (const tool of rows) {
			if (tool.definitionChanged) reviewedLocally.delete(tool.id)
		}
	})

	async function showDefinition(tool: Tool): Promise<void> {
		if (!mcpServer) return
		const serverId = mcpServer.id
		inspectTool = tool
		inspect = { state: 'loading' }
		try {
			const loaded = await getMcpToolDefinition(serverId, tool.id)
			inspect = { state: 'loaded', data: loaded }
			try {
				await markMcpToolDefinitionViewed(serverId, tool.id)
				reviewedLocally.add(tool.id)
				// Definition-viewed is a page-scope mutation: the load
				// reruns so the persisted flag replaces the local fold.
				void invalidate('plugins:page')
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
	<title>{pageName} — ava</title>
</svelte:head>

{#snippet toolRows()}
	{#each rows as tool (tool.id)}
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
				{#if mcpServer}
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
				{/if}
			</div>
			<Switch
				aria-label={`Enable ${tool.name} globally`}
				checked={queue.displayed(tool)}
				onCheckedChange={() => queue.toggle(tool)}
			/>
		</li>
	{/each}
{/snippet}

{#snippet mcpActions()}
	{@const server = mcpServer}
	{#if server && server.transport === 'http'}
		<Button
			size="sm"
			variant={server.authMode === 'oauth' ? 'outline' : 'default'}
			disabled={connecting}
			onclick={() => void connect()}
		>
			{#if connecting}
				<LoaderCircle class="size-4 animate-spin" />
			{/if}
			{server.authMode === 'oauth' ? 'Sign in again' : 'Connect OAuth'}
		</Button>
	{/if}
	<Button
		variant="ghost"
		size="sm"
		class="text-destructive hover:text-destructive"
		onclick={() => (confirmDelete = true)}
	>
		<Trash2 class="size-4" />
		Remove
	</Button>
	<Button
		variant="ghost"
		size="icon"
		aria-label={`Edit ${pageName}`}
		onclick={() => (editOpen = true)}
	>
		<Pencil class="size-4" />
	</Button>
	<Button
		variant="ghost"
		size="icon"
		aria-label={`Refresh ${pageName}`}
		disabled={refreshing}
		onclick={() => void refresh()}
	>
		<RefreshCw class="size-4 {refreshing ? 'animate-spin' : ''}" />
	</Button>
{/snippet}

<DetailShell>
	{#if mcpServer && notice}
		<OAuthNotice {notice} />
	{/if}
	<PluginHeader
		name={pageName}
		{canonicalName}
		iconUrl={snapshot?.iconUrl}
		actions={mcpServer ? mcpActions : undefined}
	/>
	{#if actionError}
		<p class="bg-destructive/10 text-destructive rounded-lg p-4">
			{actionError}
		</p>
	{/if}
	<DescriptionSection {description} />
	<!-- The server's kill switch is its own section: the Tools heading
	     below names the tool rows alone. -->
	{#if mcpServer}
		<section class="space-y-2">
			<div class="flex items-center justify-between gap-4">
				<h2 class="text-sm font-medium">Server availability</h2>
				<Switch
					aria-label={`Enable ${mcpServer.name} globally`}
					checked={serverQueue.displayed(mcpServer)}
					onCheckedChange={() => serverQueue.toggle(mcpServer)}
				/>
			</div>
			<p class="text-muted-foreground text-xs">
				Disabling the server blocks its tools for every agent; enabling makes
				them available to every agent using that server, except agents that
				disabled them.
			</p>
		</section>
		<InstructionsSection instructions={mcpServer.instructions} />
	{/if}
	{#if mcpServer && mcpServer.catalogState === 'paused'}
		<p
			role="alert"
			class="bg-destructive/10 text-destructive flex items-start gap-2 rounded-lg p-3 text-sm"
		>
			<TriangleAlert class="mt-0.5 size-4 shrink-0" />
			<span>
				Paused. The last refresh was rejected, so this server's tools stay
				unavailable to every agent until a refresh succeeds.
				{#if mcpServer.lastError}
					<span class="text-muted-foreground block text-xs"
						>{mcpServer.lastError}</span
					>
				{/if}
			</span>
		</p>
	{/if}
	<ToolsSection
		count={rows.length}
		rows={rows.length > 0 ? toolRows : undefined}
	/>
	{#if mcpServer && rows.length === 0 && mcpServer.skippedToolCount === 0}
		<p class="text-muted-foreground text-sm">
			No tools discovered yet — refresh the server to look again.
		</p>
	{/if}
	{#if mcpServer && mcpServer.skippedToolCount > 0}
		<SkippedToolsSection
			count={mcpServer.skippedToolCount}
			tools={mcpServer.skippedTools ?? []}
		/>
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
	<InfoGrid rows={infoRows} />
</DetailShell>

{#if mcpServer}
	<AlertDialog.Root bind:open={confirmDelete}>
		<AlertDialog.Content>
			<AlertDialog.Header>
				<AlertDialog.Title>Delete {mcpServer.name}?</AlertDialog.Title>
				<AlertDialog.Description>
					Its tools, and every agent's selection of those tools, are removed
					with it. This cannot be undone.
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

	<McpServerDialog bind:open={editOpen} server={mcpServer} {onsaved} />

	<OAuthSetupDialog
		bind:open={setupOpen}
		{setup}
		attemptId={setupAttempt}
		name={mcpServer.name}
		onnotice={(next) => (localNotice = next)}
		mayProceed={() => setupOpen}
	/>
{/if}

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
					class="dark:bg-input/40 max-h-80 overflow-y-auto rounded-lg p-3 text-xs leading-relaxed break-all whitespace-pre-wrap"
				>{prettyDefinition(inspect.data.definitionJson)}</pre>
			{/if}
		</div>
	</Dialog.Content>
</Dialog.Root>
