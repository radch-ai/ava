<script lang="ts">
	import ChevronUp from '@lucide/svelte/icons/chevron-up'
	import LoaderCircle from '@lucide/svelte/icons/loader-circle'
	import { onMount, tick } from 'svelte'
	import { Button, buttonVariants } from '#components/ui/button'
	import * as Dialog from '#components/ui/dialog'
	import * as DropdownMenu from '#components/ui/dropdown-menu'
	import { Input } from '#components/ui/input'
	import { Label } from '#components/ui/label'
	import { authStore } from '#lib/auth'
	import { APP_NAME } from '#lib/config'
	import {
		getServerOrigin,
		nativeTransport,
		saveServerOrigin
	} from '#lib/services/tauri'
	import { goto } from '$app/navigation'
	import { resolve } from '$app/paths'

	let {
		reloadDocument = (path: string) => window.location.replace(path)
	}: { reloadDocument?: (path: string) => void } = $props()

	const showPicker = nativeTransport

	let token = $state('')
	let error = $state<string | null>(null)
	let submitting = $state(false)
	let tokenInput = $state<HTMLInputElement | null>(null)

	let serverOrigin = $state<string | null>(null)
	let serverLoading = $state(showPicker)
	let serverError = $state<string | null>(null)
	let addressOpen = $state(false)
	let draftAddress = $state('')
	let addressError = $state<string | null>(null)
	let savingAddress = $state(false)
	let addressInput = $state<HTMLInputElement | null>(null)

	const canSubmit = $derived(
		!submitting &&
			token.trim().length > 0 &&
			!(showPicker && (serverLoading || serverOrigin === null || savingAddress))
	)

	onMount(() => {
		tokenInput?.focus()
		if (showPicker) void loadServerOrigin()
	})

	async function loadServerOrigin(): Promise<void> {
		serverLoading = true
		try {
			serverOrigin = await getServerOrigin()
			serverError = null
		} catch (e) {
			serverOrigin = null
			serverError =
				e instanceof Error
					? e.message
					: 'Could not read the saved server address.'
		} finally {
			serverLoading = false
		}
	}

	async function submit(event: SubmitEvent): Promise<void> {
		event.preventDefault()
		if (!canSubmit) return
		error = null
		submitting = true
		try {
			await authStore.submitToken(token.trim())
			await goto(resolve('/(app)'))
		} catch (e) {
			error = e instanceof Error ? e.message : 'Login failed'
		} finally {
			submitting = false
			if (error) {
				await tick()
				tokenInput?.focus()
			}
		}
	}

	function openAddressEditor(): void {
		draftAddress = serverOrigin ?? ''
		addressError = null
		addressOpen = true
		void tick().then(() => addressInput?.focus())
	}

	function clearModelOverrides(): void {
		try {
			const keys: string[] = []
			for (let i = 0; i < localStorage.length; i++) {
				const key = localStorage.key(i)
				if (key?.startsWith('ava.model.')) keys.push(key)
			}
			for (const key of keys) localStorage.removeItem(key)
		} catch {
			// Storage unavailable: nothing persisted to clear.
		}
	}

	async function saveAddress(event: SubmitEvent): Promise<void> {
		event.preventDefault()
		if (savingAddress) return
		savingAddress = true
		addressError = null
		const hadOrigin = serverOrigin !== null
		try {
			const selection = await saveServerOrigin(draftAddress.trim())
			serverOrigin = selection.origin
			serverError = null
			addressOpen = false
			if (hadOrigin && selection.changed) {
				clearModelOverrides()
				reloadDocument(resolve('/login'))
			}
		} catch (e) {
			addressError =
				e instanceof Error ? e.message : 'Could not save the server URL.'
		} finally {
			savingAddress = false
		}
	}
</script>

<div
	class="flex h-svh items-center justify-center px-4 {showPicker
		? 'pb-20'
		: ''}"
>
	<div class="w-full max-w-sm space-y-6">
		<div class="space-y-2 text-center">
			<h1 class="text-2xl font-semibold">{APP_NAME}</h1>
			<p class="text-muted-foreground text-sm">
				Enter your access token to continue
			</p>
		</div>

		<form class="space-y-4" onsubmit={submit}>
			<div class="space-y-2">
				<Label for="token">Access token</Label>
				<Input
					id="token"
					type="password"
					autocomplete="off"
					placeholder="Paste your token"
					bind:value={token}
					bind:ref={tokenInput}
					disabled={submitting}
				/>
			</div>

			{#if error}
				<p
					class="bg-destructive/10 text-destructive rounded-lg p-3 text-center text-sm"
					role="alert"
				>
					{error}
				</p>
			{/if}

			<Button type="submit" class="w-full" disabled={!canSubmit}>
				{#if submitting}
					<LoaderCircle class="mr-2 size-4 animate-spin" />
				{/if}
				Sign in
			</Button>
		</form>
	</div>
</div>

{#if showPicker}
	<div
		class="fixed inset-x-0 bottom-4 z-10 flex flex-col items-center gap-2 px-4"
	>
		<DropdownMenu.Root>
			<DropdownMenu.Trigger
				class="{buttonVariants({
					variant: 'ghost',
					size: 'sm'
				})} text-muted-foreground cursor-pointer"
				disabled={submitting || savingAddress}
			>
				<span>Logging into server: {serverOrigin ?? 'Not set'}</span>
				<ChevronUp class="size-4" aria-hidden="true" />
			</DropdownMenu.Trigger>
			<DropdownMenu.Portal>
				<DropdownMenu.Content side="top" align="center" class="w-64">
					<DropdownMenu.Item onSelect={() => openAddressEditor()}>
						Enter server URL…
					</DropdownMenu.Item>
					<DropdownMenu.Item disabled>
						Embedded server · Coming soon
					</DropdownMenu.Item>
				</DropdownMenu.Content>
			</DropdownMenu.Portal>
		</DropdownMenu.Root>
		{#if serverError}
			<p
				role="alert"
				class="bg-destructive/10 text-destructive max-w-sm rounded-lg p-2 text-center text-xs"
			>
				{serverError}
			</p>
		{/if}
	</div>

	<Dialog.Root bind:open={addressOpen}>
		<Dialog.Content>
			<Dialog.Header>
				<Dialog.Title>Server address</Dialog.Title>
				<Dialog.Description>
					Enter the origin of the Ava Server you want to use. Use HTTPS except
					for an address on this computer.
				</Dialog.Description>
			</Dialog.Header>
			<form class="space-y-4" onsubmit={saveAddress}>
				<div class="space-y-2">
					<Label for="server-url">Server URL</Label>
					<Input
						id="server-url"
						type="text"
						inputmode="url"
						autocomplete="off"
						placeholder="https://ava.example.com"
						bind:value={draftAddress}
						bind:ref={addressInput}
					/>
				</div>
				{#if addressError}
					<p
						role="alert"
						class="bg-destructive/10 text-destructive rounded-lg p-3 text-sm"
					>
						{addressError}
					</p>
				{/if}
				<Dialog.Footer>
					<Button
						type="button"
						variant="outline"
						onclick={() => (addressOpen = false)}
						disabled={savingAddress}
					>
						Cancel
					</Button>
					<Button type="submit" disabled={savingAddress}>Save</Button>
				</Dialog.Footer>
			</form>
		</Dialog.Content>
	</Dialog.Root>
{/if}
