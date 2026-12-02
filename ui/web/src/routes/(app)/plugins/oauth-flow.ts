/**
 * One Connect flow for every surface: prepare an attempt, collect client
 * setup only when the provider needs it, then follow the provider URL.
 * Callers own their busy state; this module owns the redirect guard.
 */

import type { OAuthNotice } from '#lib/services/oauth'
import { prepareOAuth, startOAuth } from '#lib/services/oauth'
import type { OAuthClientSetup, StartOAuthRequest } from '#lib/types/oauth'
import { errorMessage } from '#lib/utils/errors'

export type OAuthTarget = { catalogName: string } | { serverId: string }

/** The catalog layout's contract with the grid and every detail page. */
export interface CatalogOAuthContext {
	connect: (
		target: OAuthTarget,
		name: string,
		returnTo: string
	) => Promise<void>
}

export const CATALOG_OAUTH_KEY = 'plugins:catalog-oauth'

export interface ConnectOptions {
	/** The current plugin page the backend may return to on failure. */
	returnTo: string
	/** The plugin label shown when the attempt fails. */
	name: string
	onSetup: (setup: OAuthClientSetup, attemptId: string) => void
	onNotice: (notice: OAuthNotice) => void
	/** Defaults to a full-page navigation. */
	navigate?: (url: string) => void
	/** Asked before any navigation. When the user moved to another page
	 * while the request was in flight, the resolution belongs to the
	 * page that started it and is ignored. */
	mayProceed?: () => boolean
}

/** The one failure sentence every surface shows. */
export function oauthFailure(name: string, e: unknown): OAuthNotice {
	return {
		kind: 'error',
		message: `Connecting ${name} failed: ${errorMessage(e, 'Sign-in failed')}`
	}
}

/** Only an https provider address the backend resolved may replace the page. */
function providerURL(raw: string): string {
	let parsed: URL
	try {
		parsed = new URL(raw)
	} catch {
		throw new Error('The sign-in provider address is not usable')
	}
	if (parsed.protocol !== 'https:' || parsed.username || parsed.password) {
		throw new Error('The sign-in provider address must use https')
	}
	return parsed.toString()
}

function follow(raw: string, navigate?: (url: string) => void): void {
	const url = providerURL(raw)
	if (navigate) navigate(url)
	else window.location.assign(url)
}

/** Open a sign-in attempt and either redirect or ask for client setup. */
export async function connectOAuth(
	target: OAuthTarget,
	options: ConnectOptions
): Promise<void> {
	try {
		const prepared = await prepareOAuth({
			...target,
			returnTo: options.returnTo
		})
		if (prepared.setup) {
			options.onSetup(prepared.setup, prepared.attemptId)
			return
		}
		if (!prepared.authorizeUrl) throw new Error('The sign-in could not start')
		if (options.mayProceed && !options.mayProceed()) return
		follow(prepared.authorizeUrl, options.navigate)
	} catch (e) {
		options.onNotice(oauthFailure(options.name, e))
	}
}

/** Finish the advanced setup and follow the provider; throws on failure. */
export async function startOAuthSetup(
	attemptId: string,
	input: StartOAuthRequest,
	options: { navigate?: (url: string) => void; mayProceed?: () => boolean } = {}
): Promise<void> {
	const started = await startOAuth(attemptId, input)
	if (options.mayProceed && !options.mayProceed()) return
	follow(started.authorizeUrl, options.navigate)
}
