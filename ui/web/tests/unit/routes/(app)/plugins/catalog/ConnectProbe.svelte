<script lang="ts">
	import { getContext } from 'svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext
	} from '#routes/plugins/oauth-flow'

	const oauth = getContext<CatalogOAuthContext | undefined>(CATALOG_OAUTH_KEY)
</script>

<button
	type="button"
	onclick={() =>
		void oauth?.connect(
			{ catalogName: 'io.demo/alpha' },
			'Alpha',
			'/plugins/catalog'
		)}
>
	probe connect
</button>
