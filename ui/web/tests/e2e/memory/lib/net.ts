/**
 * Small network helpers for the memory acceptance runner: ephemeral
 * port allocation and bounded readiness polling against loopback
 * origins only.
 */

import net from 'node:net'

/** One free loopback TCP port, released before the caller binds it. */
export async function freePort(): Promise<number> {
	const server = net.createServer()
	const { promise, resolve, reject } = Promise.withResolvers<number>()
	server.once('error', reject)
	server.listen(0, '127.0.0.1', () => {
		const address = server.address()
		if (address === null || typeof address === 'string') {
			reject(new Error('no port assigned'))
			return
		}
		resolve(address.port)
	})
	const port = await promise
	const closed = Promise.withResolvers<void>()
	server.close(() => closed.resolve())
	await closed.promise
	return port
}

export async function waitForHttp(
	url: string,
	timeoutMs: number,
	options: {
		init?: RequestInit
		accept?: (status: number) => boolean
		intervalMs?: number
	} = {}
): Promise<boolean> {
	const accept =
		options.accept ?? ((status: number) => status >= 200 && status < 300)
	const deadline = Date.now() + timeoutMs
	for (;;) {
		try {
			const controller = new AbortController()
			const timer = setTimeout(() => controller.abort(), 5_000)
			const response = await fetch(url, {
				...options.init,
				signal: controller.signal
			})
			clearTimeout(timer)
			if (accept(response.status)) {
				void response.body?.cancel()
				return true
			}
			void response.body?.cancel()
		} catch {
			// not ready yet
		}
		if (Date.now() >= deadline) return false
		await new Promise((resolve) =>
			setTimeout(resolve, options.intervalMs ?? 300)
		)
	}
}
