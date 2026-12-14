//go:build tools
// +build tools

package tools

//nolint:typecheck
import _ "github.com/99designs/gqlgen" // Generator for GraphQL server
import _ "github.com/gqlgo/gqlgenc"    // Generator for GraphQL client
