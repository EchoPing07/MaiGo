package telegramassets

import "embed"

//go:embed _manifest.json CHANGELOG.md README.md assets/icon.png
var Assets embed.FS
