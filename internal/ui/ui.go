// Package ui embeds the session dashboard's static page.
package ui

import (
	"embed"
	"io/fs"
)

//go:embed static
var static embed.FS

// Files returns the dashboard's static files, rooted at the static directory.
func Files() fs.FS {
	files, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the embedded directory is fixed at compile time
	}
	return files
}
