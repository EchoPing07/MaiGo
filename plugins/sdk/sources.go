package sdk

import "embed"

// Sources 提供静态插件构建使用的 SDK 实现。生成的插件与宿主使用同版本协议。
//
//go:embed peer.go plugin.go
var Sources embed.FS
