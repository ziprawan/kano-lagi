// Package migrations embeds all versioned goose SQL migrations into the binary.
package migrations

import "embed"

// FS holds all SQL migration files under db/migrations.
//
//go:embed *.sql
var FS embed.FS
