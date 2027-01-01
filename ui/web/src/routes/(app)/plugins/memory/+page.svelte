<script lang="ts">
	import { CheckCircle2, CircleAlert, Trash2 } from '@lucide/svelte'
	import { untrack } from 'svelte'
	import ModelSelector from '#components/ModelSelector.svelte'
	import * as AlertDialog from '#components/ui/alert-dialog'
	import { Button } from '#components/ui/button'
	import { Input } from '#components/ui/input'
	import { Label } from '#components/ui/label'
	import type { ModelSelection } from '#lib/models'
	import {
		applyMemoryUpdate,
		checkMemoryUpdates,
		deleteMemoryApiKey,
		saveMemory,
		testMemoryConnection
	} from '#lib/services/memory'
	import type {
		MemoryMode,
		MemoryTestResult,
		MemoryUpdateCheckResponse,
		MemoryUpdateResponse
	} from '#lib/types/memory'
	import { errorMessage } from '#lib/utils/errors'
	import { invalidate } from '$app/navigation'
	import type { PageData } from './$types'

	let { data }: { data: PageData } = $props()

	// The draft is local state seeded once from the server snapshot; only
	// Save persists it. It resets only where this page re-fetches
	// 'memory:config', never when an ancestor load re-runs.
	let mode = $state<MemoryMode>(untrack(() => data.config?.mode ?? 'off'))
	let external = $state<{ baseUrl: string; apiKey: string }>(
		untrack(() => ({
			baseUrl: data.config?.external.baseUrl ?? '',
			apiKey: ''
		}))
	)
	let local = $state<{
		runtimePath: string
		installIfMissing: boolean
		model: ModelSelection
	}>(
		untrack(() => ({
			runtimePath: data.config?.local.runtimePath || data.defaultRuntimePath,
			installIfMissing: data.config?.local.installIfMissing ?? false,
			model: data.config?.local.model ?? null
		}))
	)
	// Survives the refetch that follows a save; cleared by the next edit.
	let justSaved = $state(false)

	let actionError = $state<string | null>(null)
	let testResult = $state<MemoryTestResult | null>(null)
	let testBusy = $state(false)
	let saveBusy = $state(false)
	let updateCheck = $state<MemoryUpdateCheckResponse | null>(null)
	let checkBusy = $state(false)
	let updateResult = $state<MemoryUpdateResponse | null>(null)
	let updateBusy = $state(false)
	let removeKeyOpen = $state(false)
	let removeKeyBusy = $state(false)
	const modes: {
		value: MemoryMode
		label: string
		description: string
	}[] = [
		{
			value: 'off',
			label: 'Off',
			description:
				'No automatic memory work; agents run on conversation context alone.'
		},
		{
			value: 'external',
			label: 'External HTTP',
			description:
				'Hindsight Cloud or a Hindsight server you run yourself, over HTTP.'
		},
		{
			value: 'local',
			label: 'Local runtime',
			description:
				'Ava starts and stops a local Hindsight runtime on this machine.'
		}
	]

	// After a re-fetch the form shows the server's snapshot: the API key
	// input clears and the saved-state sections read `data` directly.
	function resetDraft(): void {
		mode = data.config?.mode ?? 'off'
		external = { baseUrl: data.config?.external.baseUrl ?? '', apiKey: '' }
		local = {
			runtimePath: data.config?.local.runtimePath || data.defaultRuntimePath,
			installIfMissing: data.config?.local.installIfMissing ?? false,
			model: data.config?.local.model ?? null
		}
	}

	async function test(): Promise<boolean> {
		actionError = null
		testResult = null
		testBusy = true
		try {
			// Only the selected mode's fields travel; the other form stays in the browser.
			const result = await testMemoryConnection({
				mode,
				external: mode === 'external' ? external : { baseUrl: '', apiKey: '' },
				local:
					mode === 'local'
						? { ...local, model: local.model ?? undefined }
						: { runtimePath: '', installIfMissing: false }
			})
			testResult = result
			return result.ok
		} catch (e) {
			actionError = errorMessage(e, 'Failed to test connection')
			return false
		} finally {
			testBusy = false
		}
	}

	async function save(): Promise<void> {
		actionError = null
		saveBusy = true
		try {
			// PUT re-tests enabled modes server-side, so there is no
			// browser preflight to duplicate. Off saves without one.
			testResult = null
			// Only the selected mode's fields travel; the other form stays in the browser.
			await saveMemory({
				mode,
				external: mode === 'external' ? external : { baseUrl: '', apiKey: '' },
				local:
					mode === 'local'
						? { ...local, model: local.model ?? undefined }
						: { runtimePath: '', installIfMissing: false }
			})
			// The PUT response is not used: the load is the one source of
			// truth for saved state.
			await invalidate('memory:config')
			resetDraft()
			updateCheck = null
			updateResult = null
			justSaved = true
		} catch (e) {
			actionError = errorMessage(e, 'Failed to save memory configuration')
		} finally {
			saveBusy = false
		}
	}

	async function checkUpdates(): Promise<void> {
		actionError = null
		updateCheck = null
		updateResult = null
		checkBusy = true
		try {
			updateCheck = await checkMemoryUpdates()
		} catch (e) {
			actionError = errorMessage(e, 'Failed to check for updates')
		} finally {
			checkBusy = false
		}
	}

	async function applyUpdate(): Promise<void> {
		actionError = null
		updateResult = null
		updateBusy = true
		try {
			updateResult = await applyMemoryUpdate()
			if (updateResult.result.ok) updateCheck = null
		} catch (e) {
			actionError = errorMessage(e, 'Failed to update runtime')
		} finally {
			updateBusy = false
		}
	}

	// Removal is immediate and independent of Save: only the stored
	// credential goes; the draft, including a typed replacement, stays.
	async function removeStoredKey(): Promise<void> {
		if (removeKeyBusy) return
		removeKeyBusy = true
		actionError = null
		try {
			await deleteMemoryApiKey()
			await invalidate('memory:config')
		} catch (e) {
			actionError = errorMessage(e, 'Failed to remove the stored API key')
		} finally {
			removeKeyBusy = false
			// The dialog never outlives its action: an open overlay would
			// block the page — and hide this very error — behind it.
			removeKeyOpen = false
		}
	}

	const updateOwned = $derived(
		data.config !== null &&
			data.config.mode === 'local' &&
			data.config.local.avaProvisioned
	)

	// One management action at a time. Server-side serialization still
	// covers other devices; this only prevents contradictory clicks.
	const busy = $derived(
		testBusy || saveBusy || checkBusy || updateBusy || removeKeyBusy
	)

	// Servers off Linux cannot run the local runtime: the option stays
	// visible but disabled, with the reason on hover.
	const localUnsupported = $derived(!data.localSupported)
</script>

<svelte:head>
	<title>Memory — ava</title>
</svelte:head>

<div class="mx-auto max-w-[var(--content-max-width)] space-y-6 px-6 py-8">
	<header class="border-b pb-4">
		<h1 class="text-2xl font-semibold tracking-tight">Memory</h1>
		<p class="text-muted-foreground text-sm">
			Long-term memory supplements the active conversation. Hindsight extracts,
			retrieves, and consolidates facts over HTTP; ava owns the lifecycle and
			scope boundaries.
		</p>
	</header>

	{#if data.error}
		<p class="bg-destructive/10 text-destructive rounded-lg p-4">
			{data.error}
		</p>
	{:else}
		{#if actionError}
			<p class="bg-destructive/10 text-destructive rounded-lg p-4">
				{actionError}
			</p>
		{/if}
		{#if justSaved}
			<p class="text-muted-foreground text-sm">Saved.</p>
		{/if}

		<section class="space-y-3">
			<h2 class="text-sm font-medium">Deployment</h2>
			<div class="grid gap-3 sm:grid-cols-3">
				{#each modes as option (option.value)}
					<label
						class="flex cursor-pointer flex-col gap-2 rounded-lg border p-4 {mode ===
						option.value
							? 'border-primary'
							: 'border-border/60'}"
						title={option.value === 'local' && localUnsupported
							? 'Supported on Linux only — use External HTTP on this platform.'
							: undefined}
					>
						<span
							class="flex items-center gap-2 text-sm font-medium whitespace-nowrap"
						>
							<input
								type="radio"
								name="memory-mode"
								value={option.value}
								bind:group={mode}
								disabled={option.value === 'local' && localUnsupported}
								onchange={() => {
									testResult = null
									justSaved = false
								}}
							>
							{option.label}
						</span>
						<span class="text-muted-foreground text-xs">
							{option.description}
						</span>
					</label>
				{/each}
			</div>

			{#if mode === 'external'}
				<div class="space-y-3 rounded-lg border p-4">
					<div class="space-y-1.5">
						<Label for="memory-base-url">Base URL</Label>
						<Input
							id="memory-base-url"
							bind:value={external.baseUrl}
							placeholder="https://hindsight.example.com"
							oninput={() => {
								testResult = null
								justSaved = false
							}}
						/>
					</div>
					<div class="flex items-center justify-between">
						<Label for="memory-api-key">API key</Label>
						{#if data.config?.external.apiKeySet}
							<Button
								variant="ghost"
								size="icon"
								class="text-destructive size-6"
								aria-label="Remove stored API key"
								onclick={() => (removeKeyOpen = true)}
								disabled={busy}
							>
								<Trash2 class="size-4" />
							</Button>
						{/if}
					</div>
					<div class="space-y-1.5">
						<Input
							id="memory-api-key"
							type="password"
							bind:value={external.apiKey}
							oninput={() => {
								testResult = null
								justSaved = false
							}}
							placeholder={data.config?.external.apiKeySet
								? 'Stored — leave blank to keep'
								: 'Paste API key (optional)'}
						/>
					</div>
				</div>
			{:else if mode === 'local'}
				<div class="flex flex-col gap-5 rounded-lg border p-4">
					<div class="flex flex-col gap-3">
						<div class="space-y-1.5">
							<Label for="memory-runtime-path">Runtime path</Label>
							<Input
								id="memory-runtime-path"
								bind:value={local.runtimePath}
								placeholder={data.defaultRuntimePath}
								oninput={() => {
									testResult = null
									justSaved = false
								}}
							/>
							<p class="text-muted-foreground text-xs">
								Prefilled to ava's data directory. Point it at an existing
								compatible Hindsight installation to supervise that instead.
							</p>
						</div>
						<label class="flex items-start gap-2 text-xs">
							<input type="checkbox" bind:checked={local.installIfMissing}>
							<span>
								Install if missing — ava may provision the runtime at that path
								when testing or saving. Ava never installs over an unrelated
								system or package-manager installation.
							</span>
						</label>
					</div>
					<div class="space-y-1.5">
						<Label for="memory-model">Memory model</Label>
						<div id="memory-model">
							<ModelSelector
								bind:value={local.model}
								onChange={() => {
									testResult = null
									justSaved = false
								}}
							/>
						</div>
						<p class="text-muted-foreground text-xs">
							The Hindsight LLM for fact extraction and reflect — independent of
							agents' chat models.
						</p>
					</div>
				</div>
			{/if}

			<div class="flex flex-wrap items-center gap-2">
				{#if mode !== 'off'}
					<Button variant="outline" onclick={() => void test()} disabled={busy}>
						Test connection
					</Button>
				{/if}
				<Button onclick={() => void save()} disabled={busy}> Save </Button>
				{#if updateOwned && !updateCheck?.updateAvailable}
					<Button
						variant="outline"
						onclick={() => void checkUpdates()}
						disabled={busy}
					>
						Check for updates
					</Button>
				{/if}
				{#if updateCheck?.updateAvailable}
					<Button onclick={() => void applyUpdate()} disabled={busy}>
						Update to {updateCheck.latestVersion}
					</Button>
				{/if}
			</div>

			{#if testResult}
				<p
					class="flex items-center gap-2 text-sm {testResult.ok
						? 'text-emerald-700 dark:text-emerald-400'
						: 'text-destructive'}"
				>
					{#if testResult.ok}
						<CheckCircle2 class="size-4" />
					{:else}
						<CircleAlert class="size-4" />
					{/if}
					{testResult.message}
				</p>
			{/if}
			{#if updateCheck}
				<p class="text-muted-foreground text-sm">
					{#if updateCheck.updateAvailable}
						Update available: {updateCheck.currentVersion} →
						{updateCheck.latestVersion}
						{#if updateCheck.releaseUrl}
							<a
								href={updateCheck.releaseUrl}
								target="_blank"
								rel="noopener noreferrer"
								class="text-primary underline underline-offset-2"
							>
								Release notes
							</a>
						{/if}
					{:else}
						{updateCheck.message ||
							`Up to date (${updateCheck.currentVersion}).`}
					{/if}
				</p>
			{/if}
			{#if updateResult}
				<p
					class="flex items-center gap-2 text-sm {updateResult.result.ok
						? 'text-emerald-700 dark:text-emerald-400'
						: 'text-destructive'}"
				>
					{#if updateResult.result.ok}
						<CheckCircle2 class="size-4" />
					{:else}
						<CircleAlert class="size-4" />
					{/if}
					{updateResult.result.message}
				</p>
			{/if}
		</section>
	{/if}

	<AlertDialog.Root bind:open={removeKeyOpen}>
		<AlertDialog.Content>
			<AlertDialog.Header>
				<AlertDialog.Title>Remove the stored API key?</AlertDialog.Title>
				<AlertDialog.Description>
					Removal takes effect immediately. An external server that requires the
					key will stop authenticating until a replacement is saved.
				</AlertDialog.Description>
			</AlertDialog.Header>
			<AlertDialog.Footer>
				<AlertDialog.Cancel>Cancel</AlertDialog.Cancel>
				<AlertDialog.Action onclick={() => void removeStoredKey()}>
					Remove key
				</AlertDialog.Action>
			</AlertDialog.Footer>
		</AlertDialog.Content>
	</AlertDialog.Root>
</div>
