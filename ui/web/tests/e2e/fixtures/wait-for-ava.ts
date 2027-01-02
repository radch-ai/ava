import { setTimeout as sleep } from 'node:timers/promises'

async function waitForAva() {
	const url = `http://${process.env.AVA_ADDR}/healthz`
	const deadline = AbortSignal.timeout(5_000)

	while (!deadline.aborted) {
		const response = await fetch(url, {
			redirect: 'manual',
			signal: AbortSignal.any([deadline, AbortSignal.timeout(1_000)])
		}).catch(() => null)
		if (response) {
			await response.body?.cancel()
			if (response.status === 200) return
		}
		await sleep(200)
	}

	throw new Error(`Ava did not return HTTP 200 from ${url} within 5s`)
}

await waitForAva()
