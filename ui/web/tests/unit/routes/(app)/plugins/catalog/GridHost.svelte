<script lang="ts">
	import { setContext } from 'svelte'
	import PluginsPage from '#routes/plugins/catalog/+page.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext
	} from '#routes/plugins/oauth-flow'

	let {
		connect,
		signIn = async () => {}
	}: Partial<CatalogOAuthContext> & Pick<CatalogOAuthContext, 'connect'> =
		$props()
	setContext<CatalogOAuthContext>(CATALOG_OAUTH_KEY, {
		connect: (target, name, returnTo) => connect(target, name, returnTo),
		signIn: (request, name, returnTo) => signIn(request, name, returnTo)
	})
</script>

<PluginsPage />
