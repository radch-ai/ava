<script lang="ts">
	import { Button } from '#components/ui/button'
	import { Input } from '#components/ui/input'
	import { Label } from '#components/ui/label'
	import * as Select from '#components/ui/select'
	import {
		createProvider,
		deleteProvider,
		getModelsByProvider,
		updateProvider
	} from '#lib/services/providers'
	import type { Provider, ProviderProtocol } from '#lib/types/provider'

	let {
		provider,
		onsaved,
		oncancel
	}: {
		/** Undefined = creating a new provider. */
		provider?: Provider
		onsaved: () => void
		oncancel: () => void
	} = $props()

	// The draft is seeded once per form from the provider being edited;
	// a later prop change must not overwrite what the user typed.
	function initialDraft() {
		const declared = provider?.models ?? []
		return {
			name: provider?.name ?? '',
			baseUrl: provider?.baseUrl ?? '',
			// The protocol selects the listing probe and the run bridge;
			// a new provider defaults to openai.
			protocol: provider?.protocol ?? 'openai',
			// One box per model: the model id is all a model is. The
			// window rides the row, so renaming an id keeps its value.
			models: declared.map((m) => m.id),
			// Per-row declared context windows in tokens — the capacity
			// budget the server measures /compact against; blank =
			// undeclared.
			windows: declared.map((m) => m.contextWindow || '')
		}
	}
	const initial = initialDraft()
	let name = $state(initial.name)
	let baseUrl = $state(initial.baseUrl)
	let protocol = $state<ProviderProtocol>(initial.protocol)
	const protocolOptions: Array<{ value: ProviderProtocol; label: string }> = [
		{ value: 'openai', label: 'OpenAI-compatible (Responses)' },
		{ value: 'anthropic', label: 'Anthropic-compatible (Messages)' }
	]
	function protocolLabel(value: ProviderProtocol): string {
		return (
			protocolOptions.find((option) => option.value === value)?.label ?? value
		)
	}
	// Blank key keeps the stored one — the server never echoes keys,
	// only hasKey.
	let apiKey = $state('')
	let models = $state<string[]>(initial.models)
	let windows = $state<(number | '')[]>(initial.windows)
	let error = $state<string | null>(null)
	let saving = $state(false)
	// System models: fetched when an existing provider's form opens;
	// read-only, never part of the save payload.
	let systemModels = $state<string[] | null>(null)
	let systemModelsError = $state<string | null>(null)

	$effect(() => {
		if (!provider) return
		getModelsByProvider(provider.id)
			.then(({ systemModels: ids }) => {
				// The list is read-only here: the form shows ids.
				systemModels = ids
			})
			.catch((e: unknown) => {
				systemModelsError =
					e instanceof Error ? e.message : 'Failed to load models'
			})
	})

	// Delete is armed on first click, fired on the second.
	let confirmingDelete = $state(false)

	function addModel(): void {
		models.push('')
		windows.push('')
	}

	function removeModel(index: number): void {
		models.splice(index, 1)
		windows.splice(index, 1)
	}

	async function save(): Promise<void> {
		error = null
		saving = true
		try {
			if (provider) {
				// Wholesale replace: each row becomes one declared entry,
				// its window beside the id when one was typed.
				const entries = models.map((id, index) => {
					const window = windows[index]
					return typeof window === 'number' && window > 0
						? { id, contextWindow: window }
						: { id }
				})
				await updateProvider(provider.id, {
					name,
					baseUrl,
					// Only a changed protocol rides the patch: a protocol
					// change re-probes the connection server-side.
					...(protocol !== provider.protocol ? { protocol } : {}),
					apiKey: apiKey === '' ? undefined : apiKey,
					models: entries
				})
			} else {
				// Create carries the key as-is: '' = keyless.
				await createProvider({ name, baseUrl, protocol, apiKey })
			}
			onsaved()
		} catch (e) {
			error = e instanceof Error ? e.message : 'Failed to save provider'
		} finally {
			saving = false
		}
	}

	async function remove(): Promise<void> {
		if (!provider) return
		error = null
		saving = true
		try {
			await deleteProvider(provider.id)
			onsaved()
		} catch (e) {
			error = e instanceof Error ? e.message : 'Failed to delete provider'
			saving = false
		} finally {
			confirmingDelete = false
		}
	}
</script>

<form
	class="bg-card space-y-4 rounded-lg border p-4"
	onsubmit={(e) => {
		e.preventDefault()
		void save()
	}}
>
	<div class="grid gap-3 sm:grid-cols-2">
		<div class="space-y-1.5">
			<Label for="{provider?.id ?? 'new'}-name">Name</Label>
			<Input
				id="{provider?.id ?? 'new'}-name"
				bind:value={name}
				placeholder="OpenRouter"
				required
			/>
		</div>
		<div class="space-y-1.5">
			<Label for="{provider?.id ?? 'new'}-url">Base URL</Label>
			<Input
				id="{provider?.id ?? 'new'}-url"
				bind:value={baseUrl}
				placeholder="https://openrouter.ai/api/v1"
				required
			/>
		</div>
		<div class="space-y-1.5 sm:col-span-2">
			<Label for="{provider?.id ?? 'new'}-protocol">Protocol</Label>
			<Select.Root type="single" bind:value={protocol}>
				<Select.Trigger id="{provider?.id ?? 'new'}-protocol" class="w-full">
					{protocolLabel(protocol)}
				</Select.Trigger>
				<Select.Content>
					{#each protocolOptions as option (option.value)}
						<Select.Item value={option.value} label={option.label} />
					{/each}
				</Select.Content>
			</Select.Root>
		</div>
		<div class="space-y-1.5 sm:col-span-2">
			<Label for="{provider?.id ?? 'new'}-key">API key</Label>
			<Input
				id="{provider?.id ?? 'new'}-key"
				type="password"
				bind:value={apiKey}
				placeholder={provider?.hasKey
					? 'Leave empty to keep the saved key'
					: 'Paste API key (optional)'}
			/>
		</div>
	</div>

	<div class="space-y-2">
		<div class="flex items-center justify-between border-t pt-3">
			<h3 class="text-sm font-medium">System models</h3>
			<span class="text-muted-foreground text-xs"
				>fetched from the provider</span
			>
		</div>
		{#if !provider}
			<p class="text-muted-foreground text-sm">
				Listed once the provider is saved.
			</p>
		{:else if systemModelsError}
			<p class="text-destructive text-sm">{systemModelsError}</p>
		{:else if systemModels === null}
			<p class="text-muted-foreground text-sm">Loading…</p>
		{:else if systemModels.length === 0}
			<p class="text-muted-foreground text-sm">
				None found — no key, or the endpoint serves no list.
			</p>
		{:else}
			<!-- A few rows visible, the rest behind the scroll. -->
			<ul
				class="bg-muted/30 max-h-24 space-y-1 overflow-y-auto rounded-md p-2 font-mono text-xs"
			>
				{#each systemModels as model (model)}
					<li class="text-muted-foreground px-1">{model}</li>
				{/each}
			</ul>
		{/if}
	</div>

	<div class="space-y-2">
		<div class="flex items-center justify-between border-t pt-3">
			<h3 class="text-sm font-medium">Custom models</h3>
			{#if provider}
				<Button size="sm" variant="outline" type="button" onclick={addModel}>
					Add model
				</Button>
			{/if}
		</div>
		{#if !provider}
			<p class="text-muted-foreground text-sm">
				Save the provider first, then add custom models.
			</p>
		{:else if models.length === 0}
			<p class="text-muted-foreground text-sm">
				No custom models — the system list above already serves selectors.
			</p>
		{/if}
		{#each models as model, index (index)}
			<div class="flex items-center gap-2">
				<div class="flex-1">
					<Input
						bind:value={models[index]}
						placeholder="provider/model, e.g. openai/gpt-4o"
						aria-label="Model"
						required
					/>
				</div>
				<!-- Optional window: declared here only when no automatic
					source knows this model; unlisted entries are replaced
					on save. -->
				<div class="w-40">
					<Input
						type="number"
						min="1"
						max="10000000"
						bind:value={windows[index]}
						placeholder="window (tokens)"
						aria-label="Context window"
					/>
				</div>
				<Button
					size="icon"
					variant="ghost"
					type="button"
					aria-label="Remove model"
					onclick={() => removeModel(index)}
				>
					×
				</Button>
			</div>
		{/each}
	</div>

	{#if error}
		<p class="text-destructive text-sm">{error}</p>
	{/if}

	<div class="flex items-center justify-end gap-2 border-t pt-3">
		{#if provider}
			{#if confirmingDelete}
				<Button
					variant="destructive"
					type="button"
					disabled={saving}
					onclick={() => void remove()}
				>
					Delete provider?
				</Button>
				<Button
					variant="outline"
					type="button"
					onclick={() => (confirmingDelete = false)}
				>
					Keep
				</Button>
			{:else}
				<Button
					variant="destructive"
					type="button"
					disabled={saving}
					onclick={() => (confirmingDelete = true)}
				>
					Delete
				</Button>
			{/if}
		{/if}
		<Button variant="ghost" type="button" onclick={oncancel}>Cancel</Button>
		<Button type="submit" disabled={saving}>
			{saving ? 'Saving…' : 'Save'}
		</Button>
	</div>
</form>
