// Package guide embeds the guide pages, so that "zfs-tierd help --guide"
// shows the same text as this directory. It lives here because go:embed
// cannot reach files outside the package directory.
package guide

import "embed"

// Pages are the guide pages (*.md) by file name.
//
//go:embed *.md
var Pages embed.FS
