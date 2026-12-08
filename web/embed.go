// Package web contains embedded assets and the server-sent-events hub.
package web

import (
	"embed"
)

// FS embeds the UI templates and vendored static libraries into the binary.
//
//go:embed templates/* static/*
var FS embed.FS
