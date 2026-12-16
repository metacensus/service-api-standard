//go:build integration

package postgres

// Held is held for the external integration tests, which tamper with the rows it names.
var Held = held
