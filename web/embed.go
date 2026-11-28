// Package web holds the templates, icons and static files, embedded in the binary.
package web

import "embed"

// FS has templates/, static/ and icons/.
//
//go:embed templates static icons
var FS embed.FS
