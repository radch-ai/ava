/**
 * Installed service — GET /api/plugins/installed: the Plugins sidebar's
 * lean listing (entries and global switches). Detail pages fetch their
 * own by-id reads.
 */

import type { GetInstalledResponse } from '#lib/types/installed'
import { api } from './api'

/** The sidebar's whole diet: servers then built-ins, identity and switch only. */
export async function getInstalled(): Promise<GetInstalledResponse> {
	return api.get('plugins/installed').json<GetInstalledResponse>()
}
