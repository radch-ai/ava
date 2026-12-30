import { goto } from '$app/navigation'
import { resolve } from '$app/paths'
import { api } from '../services/api'

/** Thrown when a 2xx response is not the server's session proof. */
const UNEXPECTED_RESPONSE = 'Unexpected response from the server'

const AUTH_RESPONSE_DEADLINE_MS = 30_000

/**
 * The server's session proof is an empty 200. Keep the deadline active through
 * the body read because Ky's timeout ends when the response headers arrive.
 */
async function requestSessionProof(
	send: (signal: AbortSignal) => Promise<Response>
): Promise<boolean> {
	const controller = new AbortController()
	// Native requests enforce the deadline in Rust; this abort is a no-op there
	// because the native fetch ignores the signal.
	const timer = setTimeout(() => controller.abort(), AUTH_RESPONSE_DEADLINE_MS)
	try {
		const response = await send(controller.signal)
		if (response.status !== 200) return false
		return (await response.text()) === ''
	} finally {
		clearTimeout(timer)
	}
}

/**
 * Token-session auth store.
 *
 * Credential = HttpOnly `ava_session` cookie set by `POST /auth/exchange`.
 */
export class AuthStore {
	isAuthenticated = $state(false)

	/** Restore state from an existing session cookie, or start clean. */
	async initialize(): Promise<void> {
		try {
			// Session probe, not data: the HttpOnly cookie is invisible to JS,
			// so asking the server is the only way to check it. Only the
			// server's empty 200 counts — anything else is not a session.
			const isSession = await requestSessionProof((signal) =>
				api.get('auth/me', { signal })
			)
			if (isSession) {
				this.isAuthenticated = true
			} else {
				this.#clear()
			}
		} catch {
			this.#clear()
		}
	}

	/** Send the user to the login surface. */
	async login(): Promise<void> {
		await goto(resolve('/login'))
	}

	/** Exchange a long-lived token for the session cookie. */
	async submitToken(token: string): Promise<void> {
		const isSession = await requestSessionProof((signal) =>
			api.post('auth/exchange', { json: { token }, signal })
		)
		if (!isSession) {
			throw new Error(UNEXPECTED_RESPONSE)
		}
		this.isAuthenticated = true
	}

	/** Revoke the session; the layout guard handles navigation once state clears. */
	async logout(): Promise<void> {
		try {
			await api.post('auth/logout')
		} catch {
			// Session already gone server-side — clearing locally is still correct.
		}
		this.#clear()
	}

	/**
	 * Session invalid mid-app (api client saw a 401). Clearing state flips the
	 * layout guard, which sends the user back to the login surface.
	 */
	handleSessionExpired(): void {
		this.#clear()
	}

	#clear(): void {
		this.isAuthenticated = false
	}
}

export const authStore = new AuthStore()
