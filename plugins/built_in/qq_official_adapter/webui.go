package qqofficialassets

import "embed"

//go:embed _manifest.json CHANGELOG.md README.md assets/icon.svg webui.json webui/mappings.html
var WebUI embed.FS
