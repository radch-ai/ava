<svelte:head>
	<title>Subagents — ava</title>
</svelte:head>

<div class="mx-auto max-w-[var(--content-max-width)] space-y-6 px-6 py-8">
	<!-- The sidebar owns the listing and the detail page owns the
	     configuration form; this page is the overview description. -->
	<header class="space-y-3 border-b pb-4">
		<p class="text-muted-foreground text-sm">
			Reusable worker configurations an agent can call on. A subagent carries
			its own identity, instructions, and tools — no conversation, heartbeat, or
			scheduled jobs.
		</p>
		<p class="text-muted-foreground text-xs">
			Pick a subagent in the sidebar to edit it, or use Add new subagent to
			create one.
		</p>
	</header>
</div>
