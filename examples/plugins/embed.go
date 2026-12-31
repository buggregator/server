// Package plugins holds the ready Lua plugins, which the server offers to add.
package plugins

import "embed"

//go:embed *.lua
var Files embed.FS

// Shipped has a line "sha256 name" for every text a ready plugin has had since
// 2.24.0, so the server knows an old one from one the person changed. A
// changed plugin adds its line and leaves the old ones.
//
//go:embed shipped.txt
var Shipped string
