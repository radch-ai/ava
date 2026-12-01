import { describe, expect, it } from 'vitest'
import { decodeCatalogSlug, encodeCatalogSlug } from '#lib/utils/catalog-slug'

describe('catalog slugs', () => {
	it('round-trips canonical names, slashes and unicode', () => {
		for (const name of ['io.github.upstash/context7', 'io.demo/é-λ', 'a/b']) {
			const slug = encodeCatalogSlug(name)
			expect(slug).toMatch(/^[A-Za-z0-9_-]+$/)
			expect(decodeCatalogSlug(slug)).toBe(name)
		}
	})

	it('rejects malformed and noncanonical encodings', () => {
		expect(decodeCatalogSlug('')).toBeNull()
		expect(decodeCatalogSlug('a/b')).toBeNull()
		expect(decodeCatalogSlug('abc=')).toBeNull()
		// A padded spelling would alias the same entry: not the id.
		const slug = encodeCatalogSlug('io.demo/entry')
		expect(decodeCatalogSlug(`${slug}=`)).toBeNull()
	})
})
