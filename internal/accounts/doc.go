// Package accounts owns credential pool schemas (API-key and OAuth), stable
// identity, atomic pool persistence, OS keychain access, and cross-process
// mutation locking.
//
// Pool storage has two backends (the Backend enum): file keeps secret values
// inline in the 0600 pool JSON; keychain stores secret values in the OS
// keychain while the pool file carries metadata only (see store_keychain.go
// and keychain_backend.go). The backend is selected by config `credentials:`
// and resolved through NewStore's process default.
//
// It is a leaf package with no dependency on other internal/* packages.
package accounts
