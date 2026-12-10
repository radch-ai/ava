<script lang="ts">
	import { type ComponentProps, setContext } from 'svelte'
	import CatalogDetailPage from '#routes/plugins/catalog/[slugid]/+page.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext
	} from '#routes/plugins/oauth-flow'

	let {
		connect,
		signIn = async () => {},
		data
	}: Partial<CatalogOAuthContext> &
		Pick<CatalogOAuthContext, 'connect'> & {
			data: ComponentProps<typeof CatalogDetailPage>['data']
		} = $props()
	setContext<CatalogOAuthContext>(CATALOG_OAUTH_KEY, {
		connect: (target, name, returnTo) => connect(target, name, returnTo),
		signIn: (request, name, returnTo) => signIn(request, name, returnTo)
	})
</script>

<CatalogDetailPage {data} />
