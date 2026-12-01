import { getInstalled } from '#lib/services/installed'
import type { GetInstalledResponse } from '#lib/types/installed'
import { errorMessage } from '#lib/utils/errors'
import type { LayoutLoad } from './$types'

// The layout owns the sidebar's one fetch: the lean installed listing
// (identity and global switch per entry). Detail pages fetch their own
// by-id reads, so nothing page-shaped rides here, and the sidebar's
// invalidation scope is exactly this listing.
export const load: LayoutLoad = async ({ depends }) => {
	depends('plugins:sidebar')
	let installed: GetInstalledResponse | null = null
	let installedError: string | null = null
	try {
		installed = await getInstalled()
	} catch (e) {
		installedError = errorMessage(e, 'Failed to load installed plugins')
	}
	return { installed, installedError }
}

export const prerender = false
