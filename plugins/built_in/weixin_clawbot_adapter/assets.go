package weixinclawbotassets

import "embed"

//go:embed _manifest.json changelog.md README.md icon-mascot.webp webui.json web/accounts.html
var Assets embed.FS
