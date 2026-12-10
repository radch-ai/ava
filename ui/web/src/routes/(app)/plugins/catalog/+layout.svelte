<script lang="ts">
	import { type Snippet, setContext } from 'svelte'
	import {
		type OAuthNotice as OAuthNoticeModel,
		oauthReturnNotice
	} from '#lib/services/oauth'
	import type { CreateMcpServerRequest } from '#lib/types/mcp'
	import type { OAuthClientSetup } from '#lib/types/oauth'
	import { page } from '$app/state'
	import OAuthNotice from '../OAuthNotice.svelte'
	import OAuthSetupDialog from '../OAuthSetupDialog.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext,
		connectOAuth,
		type OAuthTarget
	} from '../oauth-flow'

	let { children }: { children?: Snippet } = $props()

	// One outcome banner and one setup dialog for the catalog grid and
	// every catalog detail. The return rides the URL, so a navigation
	// drops it without any expiry logic. An attempt's own state belongs
	// to the location that started it: moving on drops its banner and
	// dialog, a resolution landing after the move is ignored, and until
	// then the next attempt replaces it.
	let returned = $derived(oauthReturnNotice(page.url))
	let local = $state<OAuthNoticeModel | null>(null)
	let notice = $derived(local ?? returned)

	let setup = $state<OAuthClientSetup | null>(null)
	let setupAttempt = $state('')
	let setupName = $state('')
	let setupOpen = $state(false)

	// A same-page navigation hands back an equal location: only a real
	// move ends the attempt.
	let seenHref = page.url.href
	$effect.pre(() => {
		const href = page.url.href
		if (href === seenHref) return
		seenHref = href
		local = null
		setup = null
		setupAttempt = ''
		setupName = ''
		setupOpen = false
	})

	function connect(
		target: OAuthTarget,
		name: string,
		returnTo: string
	): Promise<void> {
		local = null
		// A resolution that lands after the user moved on belongs to the
		// page that started it, never to the one now shown.
		const startedAt = page.url.href
		const current = () => page.url.href === startedAt
		return connectOAuth(target, {
			returnTo,
			name,
			onSetup: (next, attemptId) => {
				if (!current()) return
				setup = next
				setupAttempt = attemptId
				setupName = name
				setupOpen = true
			},
			onNotice: (next) => {
				if (current()) local = next
			},
			mayProceed: current
		})
	}

	// The Add dialog signs its own draft in: the same flow, with the
	// dialog owning every outcome — no banner, failures reject.
	function signIn(
		request: CreateMcpServerRequest,
		name: string,
		returnTo: string
	): Promise<void> {
		const startedAt = page.url.href
		const current = () => page.url.href === startedAt
		return connectOAuth(
			{ request },
			{
				returnTo,
				name,
				onSetup: (next, attemptId) => {
					if (!current()) return
					setup = next
					setupAttempt = attemptId
					setupName = name
					setupOpen = true
				},
				mayProceed: current
			}
		)
	}

	setContext<CatalogOAuthContext>(CATALOG_OAUTH_KEY, { connect, signIn })
</script>

{#if notice}
	<div
		class="mx-auto w-full pt-4 md:max-w-[calc(var(--content-max-width)+2rem)]"
		class:px-6={page.route.id !== '/(app)/plugins/catalog'}
	>
		<OAuthNotice {notice} />
	</div>
{/if}

{@render children?.()}

<OAuthSetupDialog
	bind:open={setupOpen}
	{setup}
	attemptId={setupAttempt}
	name={setupName}
	onnotice={(next) => (local = next)}
	mayProceed={() => setupOpen}
/>
