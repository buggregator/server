// Package plugins holds the ready Lua plugins, which the server offers to add.
package plugins

import "embed"

//go:embed *.lua
var Files embed.FS
