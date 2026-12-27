package docs

import _ "embed"

// SwaggerYAML holds the embedded Swagger 2.0 YAML specification.
//
//go:embed swagger.yaml
var SwaggerYAML []byte

// SwaggerJSON holds the embedded Swagger 2.0 JSON specification.
//
//go:embed swagger.json
var SwaggerJSON []byte
