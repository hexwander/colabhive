package colabhive

import (
	"embed"
	"io/fs"
)

//go:embed all:web/dist
var rawWebDistFS embed.FS

// EmbeddedWebDistFS returns the build-time embedded web/dist SPA filesystem when
// the binary was built after `pnpm --dir web run build` (i.e. index.html exists).
// On fresh source checkouts where only .gitkeep is present, it returns (nil, false).
func EmbeddedWebDistFS() (fs.FS, bool) {
	sub, err := fs.Sub(rawWebDistFS, "web/dist")
	if err != nil {
		return nil, false
	}
	if _, err := fs.Stat(sub, "index.html"); err != nil {
		return nil, false
	}
	return sub, true
}
