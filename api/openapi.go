// Package api holds what is generated from the contracts besides the Go
// code: the OpenAPI reference of the surfaces integrators use.
package api

import _ "embed"

// OpenAPI is the reference of cbs.core.v1, cbs.gateway.v1, cbs.ports.v1 and
// cbs.events.v1, as `make gen` writes it (buf.gen.yaml).
//
//go:embed gen/openapi.yaml
var OpenAPI []byte
