// Reactive route state for the AppSidebar tests: `$app/state` is mocked to
// read this object, so mid-test route changes re-run the sidebar's effects
// (a plain object would not notify Svelte).
export const routeState = $state<{
	id: string | null
	params: Record<string, string>
}>({
	id: '/',
	params: {}
})

export function setRoute(
	id: string | null,
	params: Record<string, string> = {}
): void {
	routeState.id = id
	routeState.params = params
}
