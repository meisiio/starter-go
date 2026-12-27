package openapi

import _ "embed"

// ReconciliationYAML holds the embedded OpenAPI 3.0.3 contract specification.
//
//go:embed reconciliation.yaml
var ReconciliationYAML []byte
