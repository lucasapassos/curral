// Package inittemplates embeds the starter files shipped by curral init.
package inittemplates

import "embed"

// Files contains the profile examples and their shared inputs.
//
//go:embed shared standalone gateway worker kubernetes
var Files embed.FS
