// Package migrations embute os scripts SQL no binário (um único artefato para implantar).
package migrations

import "embed"

//go:embed *.sql
var FS embed.FS
