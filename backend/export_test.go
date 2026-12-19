package backend

// ErrItemNotAccepted exposes the item-not-accepted sentinel so external
// backend tests can assert error wrapping without changing the
// production API.
var ErrItemNotAccepted = errItemNotAccepted
