<script lang="ts">
	import { getContext } from 'svelte'
	import {
		CATALOG_OAUTH_KEY,
		type CatalogOAuthContext
	} from '#routes/plugins/oauth-flow'

	const oauth = getContext<CatalogOAuthContext | undefined>(CATALOG_OAUTH_KEY)
	let failure = $state('')
</script>

<button
	type="button"
	onclick={() =>
		void oauth
			?.signIn(
				{ name: 'Draft Helper', url: 'https://draft.example/mcp' },
				'Draft Helper',
				'/plugins/catalog'
			)
			.catch((e: unknown) => {
				failure = e instanceof Error ? e.message : 'failed'
			})}
>
	probe sign-in
</button>
<p data-testid="signin-failure">{failure}</p>
