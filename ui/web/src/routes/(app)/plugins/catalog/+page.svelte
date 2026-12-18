<script lang="ts">
	import { LoaderCircle, Search } from '@lucide/svelte'
	import { getContext, onMount } from 'svelte'
	import { Button } from '#components/ui/button'
	import { Input } from '#components/ui/input'
	import type { CatalogSource } from '#lib/services/catalog'
	import { getCatalogInstall, getCatalogServers } from '#lib/services/catalog'
	import type {
		CatalogInstallTemplate,
		CatalogServer
	} from '#lib/types/catalog'
	import type { CreateMcpServerRequest } from '#lib/types/mcp'
	import { errorMessage } from '#lib/utils/errors'
	import { invalidate, snapshot } from '$app/navigation'
	import { resolve } from '$app/paths'
	import CatalogEntry from '../CatalogEntry.svelte'
	import McpServerDialog from '../McpServerDialog.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext,
		isPrefixConflict
	} from '../oauth-flow'

	// One heading per listing; the buttons above choose which is live.
	const SOURCE_HEADERS: Record<
		CatalogSource,
		{ title: string; description: string }
	> = {
		featured: {
			title: 'Featured',
			description: 'A hand-picked starting point for useful MCP integrations.'
		},
		registry: {
			title: 'MCP Registry',
			description: 'Explore MCP servers published to the official registry.'
		}
	}

	// Which listing is paged. Featured — the curated snapshot — is the
	// default every visit; the registry is the full official listing.
	let source = $state<CatalogSource>('featured')
	// The search box holds the live text; appliedSearch is what the
	// loaded page reflects. Typing debounces into a fresh page 1.
	let search = $state('')
	let appliedSearch = ''
	let page = $state(0)
	// cursors[i] is the nextCursor page i answered with; page p fetches
	// with cursors[p-1], page 0 fetches cursorless.
	let cursors: string[] = []
	let servers = $state<CatalogServer[]>([])
	let nextCursor = $state('')
	let loading = $state(false)
	// The grid viewport owns scrolling: the header above and the pager
	// below sit outside it, so no row ever renders beneath either bar.
	let scrollEl = $state<HTMLDivElement | undefined>(undefined)
	let error = $state<string | null>(null)
	// Bumped by every load: a fetch that started before a newer load
	// must not repopulate the grid with a stale page when it resolves
	// last. Also stale-guards a template fetch across a source change.
	let loadGeneration = 0
	let debounce: ReturnType<typeof setTimeout> | undefined

	// Exactly one entry spins while its install template resolves; a
	// failed fetch reports above the grid — the rows stay browsable.
	let installingName = $state<string | null>(null)
	let connectingName = $state<string | null>(null)
	let installError = $state<string | null>(null)
	// The setup dialog is the app's own; the page owns only the open
	// state and the one-shot template that prefills it.
	let setupOpen = $state(false)
	let setupTemplate = $state<CatalogInstallTemplate | undefined>(undefined)
	// Connect mode: a card's Connect found its prefix taken, so the dialog
	// opens as the Add form that signs in instead of saving.
	let connectMode = $state(false)
	let connectNotice = $state<string | null>(null)

	// Connect is the layout's flow: it owns the banner and the setup dialog.
	const oauth = getContext<CatalogOAuthContext | undefined>(CATALOG_OAUTH_KEY)

	// Browsing state rides in the history entry: Back from a detail page
	// restores source, query, page, rows and scroll; a new entry still
	// starts at Featured page one. This is a snapshot, not a store — no
	// catalog data survives outside its history entry.
	type CatalogView = {
		source: CatalogSource
		search: string
		appliedSearch: string
		page: number
		cursors: string[]
		servers: CatalogServer[]
		nextCursor: string
		scrollTop: number
	}
	let restored = false
	snapshot<CatalogView>({
		id: 'plugins-catalog',
		capture: () => ({
			source,
			search,
			appliedSearch,
			page,
			cursors,
			servers,
			nextCursor,
			scrollTop: scrollEl?.scrollTop ?? 0
		}),
		restore: (view) => {
			restored = true
			source = view.source
			search = view.search
			appliedSearch = view.appliedSearch
			page = view.page
			cursors = view.cursors
			servers = view.servers
			nextCursor = view.nextCursor
			// A fetch begun before this restore is stale; its failure
			// must not replace a perfectly good restored listing.
			loadGeneration++
			loading = false
			queueMicrotask(() => {
				if (scrollEl) scrollEl.scrollTop = view.scrollTop
			})
		}
	})

	// First paint loads featured page 1 — one catalog session per visit.
	// Deferred one tick so a history snapshot claims the view first: a
	// restored listing must not double-fetch.
	onMount(() => {
		const timer = setTimeout(() => {
			if (!restored) void load()
		}, 0)
		return () => {
			clearTimeout(timer)
			clearTimeout(debounce)
			loadGeneration++
		}
	})

	/** A fresh listing starts at the top of the grid viewport. */
	function scrollTop(): void {
		if (scrollEl) scrollEl.scrollTop = 0
	}

	// reload restarts from a fresh cursorless page 1 carrying the
	// current search text.
	function reload(): void {
		page = 0
		cursors = []
		appliedSearch = search.trim()
		void load()
	}

	async function load(): Promise<void> {
		const generation = ++loadGeneration
		loading = true
		error = null
		installError = null
		try {
			const res = await getCatalogServers({
				source,
				search: appliedSearch || undefined,
				cursor: page === 0 ? undefined : cursors[page - 1],
				limit: 20
			})
			// A newer load superseded this one: its resolution is a stale
			// page and must not overwrite the newer state.
			if (generation !== loadGeneration) return
			servers = res.servers
			nextCursor = res.nextCursor ?? ''
			cursors = [...cursors.slice(0, page), res.nextCursor ?? '']
		} catch (e) {
			if (generation !== loadGeneration) return
			error = errorMessage(e, 'Failed to load the catalog')
		} finally {
			if (generation === loadGeneration) loading = false
		}
	}

	// switchSource restarts browsing on the other listing: every fetch
	// surface resets so page 1 of the new source cannot inherit the old
	// source's query, cursors, rows, or scroll offset. Clicking the
	// already-active source does nothing.
	function switchSource(next: CatalogSource): void {
		if (next === source) return
		source = next
		clearTimeout(debounce)
		search = ''
		appliedSearch = ''
		servers = []
		nextCursor = ''

		reload()
		scrollTop()
	}

	function onSearchInput(e: Event): void {
		search = (e.currentTarget as HTMLInputElement).value
		clearTimeout(debounce)
		debounce = setTimeout(applySearch, 300)
	}

	function applySearch(): void {
		// The registry rejects searches under three characters, so 1-2
		// chars keep the current page instead of erroring; an emptied box
		// reloads the unfiltered page 1.
		const query = search.trim()
		if (query.length > 0 && query.length < 3) return
		if (appliedSearch === query) return
		reload()
		scrollTop()
	}

	function next(): void {
		if (!nextCursor || loading) return
		page++
		void load()
	}

	function prev(): void {
		if (page === 0 || loading) return
		page--
		void load()
	}

	// One template read, stale-guarded across a source change: failure
	// reports above the browsable grid — no blank form, no server created.
	async function loadTemplate(
		entry: CatalogServer
	): Promise<CatalogInstallTemplate | null> {
		const generation = loadGeneration
		installingName = entry.name
		installError = null
		try {
			const template = await getCatalogInstall(entry.name)
			if (generation !== loadGeneration) return null
			return template
		} catch (e) {
			if (generation !== loadGeneration) return null
			installError = errorMessage(e, 'Failed to load the catalog template')
			return null
		} finally {
			installingName = null
		}
	}

	// A + resolves the entry's published connection definition and hands
	// it to the setup dialog as a new-server draft.
	async function install(entry: CatalogServer): Promise<void> {
		if (installingName || connectingName) return
		connectMode = false
		connectNotice = null
		setupTemplate = undefined
		const template = await loadTemplate(entry)
		if (!template) return
		setupTemplate = template
		setupOpen = true
	}

	// A failed preparation reports through the layout's banner; a
	// successful one replaces this page with the provider. A taken tool
	// prefix is the one failure the dialog owns: it opens as the Add form,
	// prefilled from the template, signing in instead of saving.
	async function connect(entry: CatalogServer): Promise<void> {
		if (connectingName || installingName) return
		const view = loadGeneration
		connectingName = entry.name
		try {
			await oauth?.connect(
				{ catalogName: entry.name },
				entry.title || entry.name,
				resolve('/(app)/plugins/catalog')
			)
		} catch (e) {
			if (!isPrefixConflict(e) || loadGeneration !== view) return
			const template = await loadTemplate(entry)
			if (!template) return
			connectMode = true
			connectNotice = errorMessage(
				e,
				'Another server already uses that tool prefix.'
			)
			setupTemplate = template
			setupOpen = true
		} finally {
			connectingName = null
		}
	}

	// The dialog's draft signs in with exactly the fields on screen; the
	// layout owns the provider flow and the setup dialog.
	function signIn(body: CreateMcpServerRequest): Promise<void> {
		return (
			oauth?.signIn(body, body.name, resolve('/(app)/plugins/catalog')) ??
			Promise.resolve()
		)
	}
</script>

<svelte:head>
	<title>Plugins — ava</title>
</svelte:head>

<div class="flex h-full min-h-0 w-full flex-col">
	<!-- Centered chrome above the grid viewport. -->
	<div
		class="mx-auto w-full pt-8 pb-5 md:max-w-[calc(var(--content-max-width)+2rem)]"
	>
		<div class="flex items-center gap-2">
			<Button
				size="sm"
				variant={source === 'featured' ? 'default' : 'outline'}
				aria-pressed={source === 'featured'}
				onclick={() => switchSource('featured')}
			>
				Featured
			</Button>
			<Button
				size="sm"
				variant={source === 'registry' ? 'default' : 'outline'}
				aria-pressed={source === 'registry'}
				onclick={() => switchSource('registry')}
			>
				MCP Registry
			</Button>
		</div>

		<header
			class="mt-3 grid grid-cols-1 items-end gap-3 sm:grid-cols-[minmax(0,1fr)_auto]"
		>
			<div class="min-w-0">
				<h1 class="text-lg font-semibold">{SOURCE_HEADERS[source].title}</h1>
				<p class="text-muted-foreground text-sm">
					{SOURCE_HEADERS[source].description}
				</p>
			</div>
			<!-- The catalog's own search; the sidebar filters only Installed. -->
			<div class="relative w-72 max-w-full">
				<Search
					class="text-muted-foreground pointer-events-none absolute start-2 top-1/2 size-4 -translate-y-1/2"
				/>
				<Input
					value={search}
					oninput={onSearchInput}
					type="search"
					placeholder="Search catalog (min 3 chars)…"
					aria-label="Search catalog"
					class="rounded-full ps-8"
				/>
			</div>
		</header>

		{#if installError}
			<p
				class="text-destructive bg-destructive/10 mt-3 rounded-lg p-3 text-sm"
				role="alert"
			>
				{installError}
			</p>
		{/if}
	</div>

	<!-- Full-width scrolling viewport: the scrollbar sits at the pane
	     edge while the grid stays centered at the content column. -->
	<div bind:this={scrollEl} class="mb-4 min-h-0 flex-1 overflow-y-auto">
		<div class="mx-auto w-full md:max-w-[calc(var(--content-max-width)+2rem)]">
			{#if loading && servers.length === 0}
				<div class="flex items-center justify-center py-16">
					<LoaderCircle class="text-muted-foreground size-6 animate-spin" />
				</div>
			{:else if error}
				<div class="flex flex-col items-center gap-2 py-8">
					<p class="text-destructive">{error}</p>
					<Button variant="outline" onclick={() => void load()}> Retry </Button>
				</div>
			{:else if servers.length === 0}
				<p class="text-muted-foreground py-8 text-center text-sm">No results</p>
			{:else}
				<div class="relative">
					{#if loading}
						<div
							class="bg-background/40 pointer-events-none absolute inset-0 z-10 flex items-center justify-center"
						>
							<LoaderCircle class="text-muted-foreground size-6 animate-spin" />
						</div>
					{/if}
					<div
						class="grid w-full grid-cols-[repeat(auto-fill,minmax(min(19rem,100%),1fr))] gap-x-6 gap-y-3 {loading
							? 'pointer-events-none opacity-50'
							: ''}"
					>
						{#each servers as entry (entry.name)}
							<CatalogEntry
								server={entry}
								busy={installingName === entry.name}
								busyConnect={connectingName === entry.name}
								onadd={() => void install(entry)}
								onconnect={() => void connect(entry)}
							/>
						{/each}
					</div>
				</div>
			{/if}
		</div>
	</div>

	<footer
		class="mx-auto flex w-full items-center justify-between border-t px-12 py-2 md:max-w-[calc(var(--content-max-width)+6rem)]"
	>
		<p class="text-muted-foreground text-xs">Page {page + 1}</p>
		<div class="flex gap-2">
			<Button
				variant="outline"
				size="sm"
				onclick={prev}
				disabled={page === 0 || loading || !!error}
			>
				Previous
			</Button>
			<Button
				variant="outline"
				size="sm"
				onclick={next}
				disabled={!nextCursor || loading || !!error}
			>
				Next
			</Button>
		</div>
	</footer>
</div>

<!-- Catalog setup reuses the app's one MCP dialog; the page stays
     mounted beneath it, so Cancel and save both preserve browsing. -->
<McpServerDialog
	bind:open={setupOpen}
	template={setupTemplate}
	connect={connectMode}
	notice={connectNotice ?? undefined}
	onsignin={signIn}
	onsaved={() => void invalidate('plugins:sidebar')}
	onclose={() => {
		setupTemplate = undefined
		connectMode = false
		connectNotice = null
	}}
/>
