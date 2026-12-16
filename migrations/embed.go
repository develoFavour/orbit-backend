// Package migrations embeds the SQL migration files into the binary so a
// container can migrate its database at startup without shipping loose files
// (ADR-0003: Render's free tier has no pre-deploy step).
package migrations

import "embed"

// FS holds every *.sql file in this directory, named NNNN_description.sql.
//
//go:embed *.sql
var FS embed.FS
