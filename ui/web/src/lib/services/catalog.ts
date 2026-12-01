/**
 * Catalog service — the /api/catalog endpoints behind the Plugins page's
 * catalog browser: one page per call, paged forward by cursor, plus
 * one entry's installation template for the Add flow. The featured
 * source pages the backend's curated snapshot; the registry source
 * proxies the official MCP Registry.
 */

import type {
	CatalogInstallTemplate,
	CatalogServerDetail,
	GetCatalogServersResponse
} from '#lib/types/catalog'
import { api } from './api'

/** Which listing the backend pages: curated featured or full registry. */
export type CatalogSource = 'featured' | 'registry'

export interface CatalogServersQuery {
	source?: CatalogSource
	search?: string
	cursor?: string
	limit?: number
}

/** One page of catalog entries; nextCursor pages forward. */
export async function getCatalogServers(
	query: CatalogServersQuery = {}
): Promise<GetCatalogServersResponse> {
	return api
		.get('catalog/servers', {
			// The backend proxies the registry synchronously (10 s
			// bound per attempt); retrying a 502 here would chain up
			// to three of those into one hung request.
			retry: { limit: 0 },
			searchParams: {
				...(query.source ? { source: query.source } : {}),
				...(query.search ? { search: query.search } : {}),
				...(query.cursor ? { cursor: query.cursor } : {}),
				limit: String(query.limit ?? 20)
			}
		})
		.json<GetCatalogServersResponse>()
}

/**
 * One entry's complete display metadata: the catalog detail page's
 * data. A missing entry is a 404, not an empty detail.
 */
export async function getCatalogServer(
	name: string
): Promise<CatalogServerDetail> {
	return api
		.get('catalog/server', {
			// Same bound as the listing: no retry chaining on a 502.
			retry: { limit: 0 },
			searchParams: { name }
		})
		.json<CatalogServerDetail>()
}

/**
 * One entry's installation template: the published connection
 * definition behind a catalog card — names the user supplies locally,
 * values the registry never publishes.
 */
export async function getCatalogInstall(
	name: string
): Promise<CatalogInstallTemplate> {
	return api
		.get('catalog/install', {
			// Same bound as the listing: no retry chaining on a 502.
			retry: { limit: 0 },
			searchParams: { name }
		})
		.json<CatalogInstallTemplate>()
}
