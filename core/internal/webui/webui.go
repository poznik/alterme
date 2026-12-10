// Package webui embeds the built web UI. The image build copies core/web/dist
// into dist/; a plain checkout carries only dist/.gitkeep.
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// FS returns the web UI rooted at dist/.
func FS() fs.FS {
	sub, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}
