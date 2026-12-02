<script lang="ts">
	import { HTTPError } from 'ky'
	import { Button } from '#components/ui/button'
	import * as Dialog from '#components/ui/dialog'
	import { Input } from '#components/ui/input'
	import { Label } from '#components/ui/label'
	import type { OAuthNotice } from '#lib/services/oauth'
	import type { OAuthClientSetup } from '#lib/types/oauth'
	import { errorMessage } from '#lib/utils/errors'
	import { oauthFailure, startOAuthSetup } from './oauth-flow'

	let {
		open = $bindable(false),
		setup = null,
		attemptId = '',
		name,
		onnotice,
		navigate = undefined,
		mayProceed = undefined
	}: {
		open?: boolean
		setup?: OAuthClientSetup | null
		attemptId?: string
		name: string
		onnotice: (notice: OAuthNotice) => void
		navigate?: (url: string) => void
		/** Asked before the provider navigation: false means the host page
		 * moved on and the tab must stay where it is. */
		mayProceed?: () => boolean
	} = $props()

	// Fresh fields per open; the secret is write-only and never echoed.
	let clientId = $state('')
	let clientSecret = $state('')
	let saving = $state(false)
	let error = $state<string | null>(null)

	function reset(): void {
		clientId = ''
		clientSecret = ''
		error = null
		saving = false
	}

	let wasOpen = false
	// bits-ui reports only its own open/close writes, never a
	// parent-driven open: reset on either transition so the write-only
	// secret never outlives the dialog, however it closed.
	$effect.pre(() => {
		const now = open
		if (now !== wasOpen) reset()
		wasOpen = now
	})

	function close(): void {
		if (saving) return
		open = false
		reset()
	}

	async function submit(): Promise<void> {
		if (saving) return
		if (!clientId.trim()) {
			error = 'Enter the client ID the provider issued.'
			return
		}
		saving = true
		error = null
		try {
			await startOAuthSetup(
				attemptId,
				{
					clientId: clientId.trim(),
					...(clientSecret.trim() ? { clientSecret: clientSecret.trim() } : {})
				},
				{ navigate, mayProceed }
			)
			open = false
		} catch (e) {
			// A rejected credential is the user's to fix in place; anything
			// else ends the attempt and reports through the shared banner.
			if (e instanceof HTTPError && e.response.status === 400) {
				error = errorMessage(
					e,
					'These client credentials do not match what the provider requires'
				)
			} else {
				open = false
				onnotice(oauthFailure(name, e))
			}
		} finally {
			saving = false
		}
	}
</script>

<Dialog.Root
	{open}
	onOpenChange={(next) => {
		open = next
	}}
>
	<Dialog.Content
		class="sm:max-w-lg"
		showCloseButton={!saving}
		onEscapeKeydown={(event) => {
			// An in-flight start owns the dialog: dismissing it must not
			// navigate the tab away behind the user's back.
			if (saving) event.preventDefault()
		}}
		onInteractOutside={(event) => {
			if (saving) event.preventDefault()
		}}
	>
		<Dialog.Header>
			<Dialog.Title>Finish sign-in setup</Dialog.Title>
			<Dialog.Description>
				This provider does not register clients automatically. Create an OAuth
				app in its developer settings with the callback URL below as the
				redirect URI, then paste the client ID and secret it gives you.
			</Dialog.Description>
		</Dialog.Header>
		<form
			class="space-y-4"
			onsubmit={(e) => {
				e.preventDefault()
				void submit()
			}}
		>
			<!-- Both addresses are facts to carry to the provider's own
			     registration form, so they are text, never inputs. -->
			<dl class="divide-border/40 divide-y text-sm">
				<div
					class="grid grid-cols-1 gap-1 py-2 first:pt-0 last:pb-0 sm:grid-cols-[7rem_minmax(0,1fr)] sm:gap-3"
				>
					<dt class="text-muted-foreground">Provider</dt>
					<dd class="min-w-0 break-words select-all">{setup?.issuer}</dd>
				</div>
				<div
					class="grid grid-cols-1 gap-1 py-2 first:pt-0 last:pb-0 sm:grid-cols-[7rem_minmax(0,1fr)] sm:gap-3"
				>
					<dt class="text-muted-foreground">Callback URL</dt>
					<dd class="min-w-0 break-words select-all">{setup?.callbackUrl}</dd>
				</div>
			</dl>
			<div class="space-y-1.5">
				<Label for="oauth-client-id">Client ID</Label>
				<Input id="oauth-client-id" bind:value={clientId} />
			</div>
			<div class="space-y-1.5">
				<Label for="oauth-client-secret">Client secret (optional)</Label>
				<Input
					id="oauth-client-secret"
					type="password"
					autocomplete="off"
					bind:value={clientSecret}
				/>
			</div>
			{#if error}
				<p
					role="alert"
					class="bg-destructive/10 text-destructive rounded-lg p-3 text-sm"
				>
					{error}
				</p>
			{/if}
			<Dialog.Footer>
				<Button
					type="button"
					variant="outline"
					onclick={close}
					disabled={saving}
				>
					Cancel
				</Button>
				<Button type="submit" disabled={saving}>
					{saving ? 'Opening provider…' : 'Continue to sign-in'}
				</Button>
			</Dialog.Footer>
		</form>
	</Dialog.Content>
</Dialog.Root>
