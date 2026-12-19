package ui

import "embed"

//go:embed index.html
var IndexHTML []byte

//go:embed all:vendor
var VendorFS embed.FS
