<svelte:head>
	<title>Plugins — ava</title>
</svelte:head>

<div class="mx-auto max-w-[var(--content-max-width)] space-y-6 px-6 py-8">
	<!-- The sidebar owns the installed list and the detail pages own
	     every switch; adding and editing live in the dialog. This page
	     is the overview description. -->
	<header class="space-y-3 border-b pb-4">
		<p class="text-muted-foreground text-sm">
			Tools your agents can use. Disabling a tool globally blocks access for
			every agent, whatever its own switch says. Enabling a tool makes it
			available to every agent using that server, except agents that disabled
			it.
		</p>
		<p class="text-muted-foreground text-xs">
			Built-in tools are enabled by default; a newly discovered MCP tool starts
			on. Each agent can opt out of an enabled tool in its Tools panel.
		</p>
	</header>
</div>
