// Package docs holds the service's OpenAPI document. The service serves it
// at /workspaces/q/openapi, and contracts.CheckOpenAPI (internal/contracts)
// keeps it in step with the routes.
package docs

import _ "embed"

// OpenAPI is the document, docs/openapi.yml.
//
//go:embed openapi.yml
var OpenAPI []byte
