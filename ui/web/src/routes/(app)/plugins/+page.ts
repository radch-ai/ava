import { redirect } from '@sveltejs/kit'
import { resolve } from '$app/paths'
import type { PageLoad } from './$types'

export const prerender = false

// The catalog is its own route: installed plugins and any future plugin
// family are siblings of the browser, not children of it.
export const load: PageLoad = () => {
	redirect(307, resolve('/(app)/plugins/catalog'))
}
