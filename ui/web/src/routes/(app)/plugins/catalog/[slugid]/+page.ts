import { error } from '@sveltejs/kit'
import { HTTPError } from 'ky'

import { getCatalogServer } from '#lib/services/catalog'
import { decodeCatalogSlug } from '#lib/utils/catalog-slug'

import type { PageLoad } from './$types'

// maxCatalogName mirrors the backend detail endpoint's bound: a longer
// canonical name is a malformed id, not an upstream failure.
const maxCatalogName = 256

// A detail URL carries the canonical registry name, not a browsing
// session: a direct load or reload works on its own. A malformed id and
// a vanished entry are real client errors; an upstream fault is its own
// retryable failure, never an empty page.
export const load: PageLoad = async ({ params }) => {
	const name = decodeCatalogSlug(params.slugid)
	if (!name || name.length > maxCatalogName)
		error(400, 'Invalid catalog entry id')
	try {
		return { detail: await getCatalogServer(name) }
	} catch (e) {
		if (e instanceof HTTPError && e.response.status === 404) {
			error(404, 'Catalog entry not found')
		}
		error(502, 'Catalog unavailable')
	}
}

export const prerender = false
