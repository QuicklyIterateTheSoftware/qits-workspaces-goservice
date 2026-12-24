// Package store is the service's database access: SQL in queries/, compiled to Go by sqlc on
// pgx. The generated files are committed; run `sqlc generate` after changing a query or a
// migration.
//
// The words of the schema's checks are the enums of docs/openapi.yml (internal/apigen); a row holds
// their text. UNAVAILABLE of WorkspaceRuntimeStatus is computed on read and never stored, and
// WorkspacePlacement is answered and not stored: DIRECT is not ported (owner ruling 2026-12-07).
package store
