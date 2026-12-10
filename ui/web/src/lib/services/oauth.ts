/**
 * OAuth sign-in service — the /api/mcp/oauth endpoints behind Connect.
 * The browser only asks for an attempt and follows the authorize URL;
 * codes, tokens and secrets stay on the server.
 */

import type {
	PrepareOAuthRequest,
	PrepareOAuthResponse,
	StartOAuthRequest,
	StartOAuthResponse
} from '#lib/types/oauth'
import { api } from './api'

/** A one-line outcome banner: a failure names the plugin, success does not. */
export interface OAuthNotice {
	kind: 'error' | 'success'
	message: string
}

/** Ask ava to open a sign-in attempt; nothing is installed yet. */
export function prepareOAuth(
	input: PrepareOAuthRequest
): Promise<PrepareOAuthResponse> {
	return api
		.post('mcp/oauth/prepare', { json: input })
		.json<PrepareOAuthResponse>()
}

/** Complete required client setup; answers the provider URL to follow. */
export function startOAuth(
	attemptId: string,
	input: StartOAuthRequest
): Promise<StartOAuthResponse> {
	return api
		.post(`mcp/oauth/attempts/${attemptId}/start`, { json: input })
		.json<StartOAuthResponse>()
}

/** The banner a sign-in return carries in its URL, if any. */
export function oauthReturnNotice(
	url: { searchParams: { get(name: string): string | null } },
	fallbackName = ''
): OAuthNotice | null {
	const params = url.searchParams
	// A failure always wins: a stale success marker must not hide the
	// outcome the backend actually returned.
	const reason = params.get('oauth_error')
	if (!reason && params.get('oauth') === 'connected') {
		return { kind: 'success', message: 'Connected successfully' }
	}
	if (!reason) return null
	// Own keys only: the URL is attacker-shaped, and a reason such as
	// `constructor` must not reach Object.prototype.
	const text = Object.hasOwn(OAUTH_ERROR_MESSAGES, reason)
		? OAUTH_ERROR_MESSAGES[reason]
		: OAUTH_ERROR_MESSAGES.failed
	const name = params.get('oauth_name')?.trim() || fallbackName.trim()
	if (!name) {
		// The generic text already reads as a sentence; repeating the
		// prefix would render "Sign-in failed: Sign-in failed."
		return {
			kind: 'error',
			message:
				text === OAUTH_ERROR_MESSAGES.failed ? text : `Sign-in failed: ${text}`
		}
	}
	return { kind: 'error', message: `Connecting ${name} failed: ${text}` }
}

/**
 * Static text per allowlisted backend reason. Provider output never
 * reaches a return URL, so nothing here is attacker-authored.
 */
const OAUTH_ERROR_MESSAGES: Record<string, string> = {
	denied: 'Sign-in was declined.',
	expired: 'The sign-in attempt expired. Try again.',
	session_lost: 'Your ava session ended during sign-in. Start again.',
	issuer_mismatch:
		'The sign-in provider did not match the one this attempt started with.',
	exchange_failed: 'The sign-in could not be completed with the provider.',
	verify_failed:
		'The MCP connection could not be verified with the new sign-in.',
	conflict: 'Another server already uses this tool prefix. Change the name.',
	target_changed: 'The server changed before sign-in completed. Try again.',
	failed: 'Sign-in failed.'
}
