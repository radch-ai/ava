/**
 * Reactive page URL for tests that change the location in place: a
 * plain module-level `$state` so the `$app/state` mock can hand the
 * component a getter the layout's `$derived` actually tracks.
 */
export const pageUrl = $state({
	url: new URL('http://ava.test/plugins/catalog')
})
