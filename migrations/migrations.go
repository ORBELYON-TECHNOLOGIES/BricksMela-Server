// Package migrations embeds the reviewed, reversible schema migrations
// (section 24), applied with goose.
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
