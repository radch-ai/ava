import { Channel, invoke } from '@tauri-apps/api/core'

/** The UI was built for an installed Tauri client (not a browser origin). */
export const nativeTransport = import.meta.env.MODE === 'tauri'

export class NativeBridgeError extends Error {
	constructor(
		readonly code: string,
		message: string
	) {
		super(message)
		this.name = 'NativeBridgeError'
	}
}

function nativeError(error: unknown): Error {
	if (typeof error === 'object' && error !== null) {
		const maybe = error as { code?: unknown; message?: unknown }
		if (typeof maybe.message === 'string') {
			return new NativeBridgeError(
				typeof maybe.code === 'string' ? maybe.code : 'native_error',
				maybe.message
			)
		}
	}
	if (typeof error === 'string' && error) {
		return new NativeBridgeError('native_error', error)
	}
	return new NativeBridgeError('native_error', 'Native request failed.')
}

interface NativeApiRequest {
	method: string
	target: string
	contentType: string | null
	accept: string | null
	body: string | null
}

interface NativeApiResponse {
	status: number
	contentType: string | null
	body: string | null
}

/**
 * Native fetch for the shared ky client. Rust addresses the path and query
 * against the selected server and attaches the in-memory session. Only the
 * method, path and query, the content-type and accept request headers, a
 * UTF-8 text body, and the response status, content-type and text body cross
 * the bridge; AbortSignal and every other header are ignored.
 */
export async function nativeFetch(
	input: RequestInfo | URL,
	init?: RequestInit
): Promise<Response> {
	const request =
		input instanceof Request && init === undefined
			? input
			: new Request(input, init)
	const url = new URL(request.url)
	let body: string | null = null
	if (request.body !== null) {
		body = await request.text()
	}
	const payload: NativeApiRequest = {
		method: request.method,
		target: `${url.pathname}${url.search}`,
		contentType: request.headers.get('content-type'),
		accept: request.headers.get('accept'),
		body
	}
	let result: NativeApiResponse
	try {
		result = await invoke<NativeApiResponse>('api_request', {
			request: payload
		})
	} catch (error) {
		throw nativeError(error)
	}
	if (
		typeof result?.status !== 'number' ||
		result.status < 200 ||
		result.status > 599
	) {
		throw new NativeBridgeError(
			'unexpected_response',
			'Unexpected response from the server'
		)
	}
	const headers = new Headers()
	if (result.contentType) headers.set('content-type', result.contentType)
	const bodyless =
		result.status === 204 || result.status === 205 || result.status === 304
	return new Response(bodyless ? null : (result.body ?? ''), {
		status: result.status,
		headers
	})
}

export interface ServerSelection {
	origin: string
	changed: boolean
}

export async function getServerOrigin(): Promise<string | null> {
	try {
		return await invoke<string | null>('server_origin')
	} catch (error) {
		throw nativeError(error)
	}
}

export async function saveServerOrigin(
	address: string
): Promise<ServerSelection> {
	try {
		return await invoke<ServerSelection>('set_server_origin', { address })
	} catch (error) {
		throw nativeError(error)
	}
}

export type ChatCloseReason = 'lost' | 'invalidated' | 'unauthorized'

export interface ChatTransport {
	readonly open: boolean
	send(text: string): void
	close(): void
}

type NativeSocketEvent =
	| { type: 'open' }
	| { type: 'text'; text: string }
	| { type: 'close'; reason: ChatCloseReason }

export function openNativeSocket(
	onMessage: (text: string) => void,
	onClose: (reason: ChatCloseReason) => void
): ChatTransport {
	const socketId = crypto.randomUUID()
	let open = false
	let closed = false
	let sendQueue = Promise.resolve()

	const finish = (reason: ChatCloseReason) => {
		if (closed) return
		closed = true
		open = false
		onClose(reason)
	}

	const channel = new Channel<NativeSocketEvent>()
	channel.onmessage = (event) => {
		if (closed) return
		if (event.type === 'open') {
			open = true
			return
		}
		if (event.type === 'text') {
			onMessage(event.text)
			return
		}
		if (event.type === 'close') {
			finish(event.reason)
		}
	}

	const registration = invoke<void>('socket_open', {
		socketId,
		events: channel
	})
	void registration.catch((error: unknown) => {
		if (closed) return
		const failure = nativeError(error)
		const code =
			failure instanceof NativeBridgeError ? failure.code : 'native_error'
		finish(
			code === 'not_authenticated' || code === 'unauthorized'
				? 'unauthorized'
				: 'lost'
		)
	})

	return {
		get open() {
			return open && !closed
		},
		send(text: string) {
			if (!open || closed) throw new Error('not connected')
			sendQueue = sendQueue
				.then(() => invoke<void>('socket_send', { socketId, text }))
				.catch(() => {
					// The socket task reports loss/invalidation through its channel.
				})
		},
		close() {
			if (closed) return
			closed = true
			open = false
			void registration
				.then(() => invoke<void>('socket_close', { socketId }))
				.catch(() => {})
		}
	}
}
