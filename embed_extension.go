// Package colabhive exposes build-time embedded companion assets (such as the
// unpacked Chrome/Edge MV3 browser extension) so standalone desktop and CLI
// binaries can extract them on demand without requiring the source repository.
package colabhive

import (
	"embed"
	"io/fs"
)

//go:embed browser-extension/manifest.json
//go:embed browser-extension/agent.js
//go:embed browser-extension/background.js
//go:embed browser-extension/content.js
//go:embed browser-extension/offscreen.html
//go:embed browser-extension/offscreen.js
//go:embed browser-extension/popup.html
//go:embed browser-extension/popup.css
//go:embed browser-extension/popup.js
//go:embed browser-extension/LICENSE-colab-gpu-grabber.txt
//go:embed browser-extension/THIRD_PARTY_NOTICES.md
//go:embed browser-extension/README.md
var rawBrowserExtensionFS embed.FS

// BrowserExtensionFS returns a read-only filesystem rooted at the contents of
// browser-extension/ (manifest.json, agent.js, background.js, popup, etc.).
func BrowserExtensionFS() fs.FS {
	sub, err := fs.Sub(rawBrowserExtensionFS, "browser-extension")
	if err != nil {
		panic("colabhive: embedded browser-extension subtree missing: " + err.Error())
	}
	return sub
}
