<script lang="ts">
	import { getContext } from 'svelte'
	import { getCatalogInstall } from '#lib/services/catalog'
	import type { CatalogInstallTemplate } from '#lib/types/catalog'
	import type {
		CreateMcpServerRequest,
		McpServerWithToolsResponse
	} from '#lib/types/mcp'
	import { errorMessage } from '#lib/utils/errors'
	import { goto, invalidate } from '$app/navigation'
	import { resolve } from '$app/paths'
	import { page } from '$app/state'
	import CatalogActions from '../../CatalogActions.svelte'
	import DescriptionSection from '../../detail/DescriptionSection.svelte'
	import DetailShell from '../../detail/DetailShell.svelte'
	import InfoGrid from '../../detail/InfoGrid.svelte'
	import PluginHeader from '../../detail/PluginHeader.svelte'
	import McpServerDialog from '../../McpServerDialog.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext,
		isPrefixConflict
	} from '../../oauth-flow'
	import type { PageData } from './$types'

	let { data }: { data: PageData } = $props()

	let detail = $derived(data.detail)
	let label = $derived(detail.title || detail.name)
	// The namespace names where the entry was published, not a verified
	// developer identity.
	let namespace = $derived(
		detail.name.includes('/')
			? detail.name.slice(0, detail.name.indexOf('/'))
			: ''
	)

	// The page shows what the registry publishes and nothing it does
	// not: absent facts remove their row instead of being guessed.
	let infoRows = $derived([
		{ label: 'Type', value: 'MCP server' },
		{ label: 'Registry name', value: detail.name },
		{ label: 'Publisher namespace', value: namespace },
		{ label: 'Catalog version', value: detail.version ?? '' },
		{ label: 'Transport', chips: detail.transports },
		{ label: 'Source', href: detail.repositoryUrl ?? '' },
		{ label: 'Website', href: detail.websiteUrl ?? '' }
	])

	// Add resolves the published connection definition and hands it to
	// the app's one setup dialog. Failure stays here: no blank form.
	let installing = $state(false)
	let addError = $state<string | null>(null)
	let setupOpen = $state(false)
	let setupTemplate = $state<CatalogInstallTemplate | undefined>(undefined)
	// Connect mode: Connect found its prefix taken, so the dialog opens as
	// the Add form that signs in instead of saving.
	let connectMode = $state(false)
	let connectNotice = $state<string | null>(null)

	// Connect is the layout's flow: the banner and setup dialog live there.
	const oauth = getContext<CatalogOAuthContext | undefined>(CATALOG_OAUTH_KEY)
	let connecting = $state(false)

	async function loadTemplate(): Promise<CatalogInstallTemplate | null> {
		installing = true
		addError = null
		try {
			return await getCatalogInstall(detail.name)
		} catch (e) {
			addError = errorMessage(e, 'Failed to load the catalog template')
			return null
		} finally {
			installing = false
		}
	}

	async function add(): Promise<void> {
		if (installing) return
		connectMode = false
		connectNotice = null
		setupTemplate = undefined
		const template = await loadTemplate()
		if (!template) return
		setupTemplate = template
		setupOpen = true
	}

	// A taken prefix opens the Add form prefilled, signing in instead of
	// saving; every other failure reports through the layout's banner.
	async function connect(): Promise<void> {
		if (connecting || installing) return
		connecting = true
		try {
			await oauth?.connect(
				{ catalogName: detail.name },
				label,
				page.url.pathname
			)
		} catch (e) {
			if (!isPrefixConflict(e)) return
			const template = await loadTemplate()
			if (!template) return
			connectMode = true
			connectNotice = errorMessage(
				e,
				'Another server already uses that tool prefix.'
			)
			setupTemplate = template
			setupOpen = true
		} finally {
			connecting = false
		}
	}

	function signIn(body: CreateMcpServerRequest): Promise<void> {
		return (
			oauth?.signIn(body, body.name, page.url.pathname) ?? Promise.resolve()
		)
	}

	// A save from this page lands on the new server's own page: its
	// snapshot and real tools are what the user wants to see next. Grid
	// + keeps its stay-on-grid behavior (this page's caller differs).
	function onsaved(result?: McpServerWithToolsResponse): void {
		void invalidate('plugins:sidebar')
		if (result?.server.id) {
			void goto(
				resolve('/(app)/plugins/installed/[kind]/[id]', {
					kind: 'mcp',
					id: result.server.id
				})
			)
		}
	}
</script>

<svelte:head>
	<title>{label} — ava</title>
</svelte:head>

<DetailShell>
	<PluginHeader
		name={label}
		canonicalName={detail.name}
		iconUrl={detail.iconUrl}
	>
		{#snippet actions()}
			<CatalogActions
				entry={detail}
				size="sm"
				busyAdd={installing}
				busyConnect={connecting}
				onadd={() => void add()}
				onconnect={() => void connect()}
			/>
		{/snippet}
	</PluginHeader>

	{#if addError}
		<p
			class="bg-destructive/10 text-destructive rounded-lg p-3 text-sm"
			role="alert"
		>
			{addError}
		</p>
	{/if}

	<DescriptionSection description={detail.description ?? ''} />

	<InfoGrid rows={infoRows} />
</DetailShell>

<!-- The shared setup dialog; the page stays mounted beneath it, so
     Cancel preserves the detail view unchanged. -->
<McpServerDialog
	bind:open={setupOpen}
	template={setupTemplate}
	connect={connectMode}
	notice={connectNotice ?? undefined}
	onsignin={signIn}
	{onsaved}
	onclose={() => {
		setupTemplate = undefined
		connectMode = false
		connectNotice = null
	}}
/>
