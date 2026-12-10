// Package gateui embeds the built gatekeeper web UI. The image build copies
// core/web/dist-gate into dist/; a plain checkout carries only dist/.gitkeep.
package gateui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var files embed.FS

// FS returns the gatekeeper web UI rooted at dist/.
func FS() fs.FS {
	sub, err := fs.Sub(files, "dist")
	if err != nil {
		panic(err)
	}
	return sub
}
