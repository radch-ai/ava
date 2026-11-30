<script lang="ts">
	import * as Tooltip from '#components/ui/tooltip/index.js';
	import { cn, type WithElementRef } from '#lib/utils.js';
	import type { HTMLAttributes } from 'svelte/elements';
	import { SIDEBAR_WIDTH, SIDEBAR_WIDTH_ICON } from './constants.js';
	import { setSidebar } from './context.svelte.js';
	import { IsMobile } from '#lib/hooks/is-mobile.svelte.js';

	// Check if mobile to set default collapsed state
	const isMobile = new IsMobile();

	let {
		ref = $bindable(null),
		open = $bindable(!isMobile.current),
		onOpenChange = () => {},
		class: className,
		style,
		children,
		...restProps
	}: WithElementRef<HTMLAttributes<HTMLDivElement>> & {
		open?: boolean;
		onOpenChange?: (open: boolean) => void;
	} = $props();

	const sidebar = setSidebar({
		open: () => open,
		// Programmatic shifts (management views, mobile overlay) must not
		// touch browser persistence — user toggles own the store.
		setOpen: (value: boolean) => {
			open = value;
			onOpenChange(value);
		}
	});
</script>

<Tooltip.Provider delayDuration={0}>
	<div
		data-slot="sidebar-wrapper"
		style="--sidebar-width: {SIDEBAR_WIDTH}; --sidebar-width-icon: {SIDEBAR_WIDTH_ICON}; {style}"
		class={cn(
			'group/sidebar-wrapper flex min-h-svh w-full has-data-[variant=inset]:bg-sidebar',
			className
		)}
		bind:this={ref}
		{...restProps}
	>
		{@render children?.()}
	</div>
</Tooltip.Provider>
