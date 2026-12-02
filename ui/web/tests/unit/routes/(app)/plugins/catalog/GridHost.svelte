<script lang="ts">
	import { setContext } from 'svelte'
	import PluginsPage from '#routes/plugins/catalog/+page.svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext
	} from '#routes/plugins/oauth-flow'

	let { connect }: CatalogOAuthContext = $props()
	setContext<CatalogOAuthContext>(CATALOG_OAUTH_KEY, {
		connect: (target, name, returnTo) => connect(target, name, returnTo)
	})
</script>

<PluginsPage />
