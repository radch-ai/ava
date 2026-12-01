import { describe, expect, it, vi } from 'vitest'
import { getCatalogServer } from '#lib/services/catalog'
import { encodeCatalogSlug } from '#lib/utils/catalog-slug'
import { load } from '#routes/plugins/catalog/[slugid]/+page'

vi.mock('#lib/services/catalog', () => ({ getCatalogServer: vi.fn() }))

describe('catalog detail load', () => {
	it('rejects an overlong canonical name locally as a client error', async () => {
		const name = 'x'.repeat(257)
		await expect(
			load({ params: { slugid: encodeCatalogSlug(name) } } as never)
		).rejects.toMatchObject({ status: 400 })
		expect(getCatalogServer).not.toHaveBeenCalled()
	})
})
